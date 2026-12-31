package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/agnivade/levenshtein"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/schemanoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/sigv4"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// flakyHeaders is retained for this package's tests, which enumerate the list.
// models.FlakyHeaders is the definition; production code here reaches it via
// flakyHeaderNoise().
var flakyHeaders = models.FlakyHeaders

type req struct {
	method string
	url    *url.URL
	header http.Header
	body   []byte
	raw    []byte
	// client is the connection the call came on, watched for its end while
	// a heavy call waits and is matched (admit); nil for none.
	client net.Conn
	// encoded is the body as the client sent it, before its Content-Encoding
	// was undone into body; nil when it had none.
	encoded []byte
	// arrived is when keploy had read the whole request (zero: unknown):
	// the app sent it, and read whatever clock it carries, no later.
	arrived time.Time
	// tls is true when the live outgoing HTTP request arrived over a TLS
	// connection (dstCfg.TLSCfg != nil, *tls.Conn, or explicit https scheme).
	tls bool
	// headerValueOnly holds lowercased header names whose values are ignored
	// when present on both recorded and live requests while presence remains
	// strictly enforced (populated from RequestNoise.HeaderValueOnly with zero
	// extra per-request allocation).
	headerValueOnly map[string]bool
	// readOnlyState caches isReadOnlyHTTPInput(req): 0=unset, 1=false, 2=true.
	readOnlyState int8
	// written is, for a call of another parser that the learn step decides
	// (LearnMatch), the answer that parser writes for a recording the learn
	// step serves it: it may write another one than the learn step gives it
	// (SQS sets a send's digests over the message sent), or none (nil),
	// which the learn step asks before it takes the recording, and then
	// refuses it. nil written: the answer served is the one written. The
	// learn step states its view of a serve with the answer written
	// (servedExchange).
	written func(served *models.Mock) *models.Mock
	// Lazily decoded live JSON body so each request is decoded at most once
	// across exact comparison, array-order, noise-detect, and dynamic matching.
	jsonDecoded bool
	jsonDoc     interface{}
	jsonOK      bool
	// Last recorded JSON body decoded while matching this request, reused by
	// post-serve marked-field notice checks above maxCachedRecordedJSONBytes
	// without keeping large docs in the global cache.
	lastRecReq *models.HTTPReq
	lastRecDoc interface{}
	lastRecOK  bool

	// Per-call cached equal-leaf hashes, exact request fingerprints, and
	// streaming body prints so a large live body is hashed once per call.
	eqLeafSet      bool
	eqLeafKey      string
	eqLeafClock    time.Time
	eqLeafHasKnown bool
	eqLeafVals     []uint64

	exactFPSet  bool
	exactFPKey  string
	exactFPOK   bool
	exactFP     [32]byte
	exactFPMore map[string]cachedExactFP

	plainPrintSet bool
	plainPrintOK  bool
	plainPrintSum uint64

	noisePrintSet bool
	noisePrintKey string
	noisePrintOK  bool
	noisePrintSum uint64

	maskedPrintSet  bool
	maskedPrintKey  string
	maskedPrintOK   bool
	maskedPrintSum  uint64
	maskedPrintMore map[string]cachedMaskedPrint
}

type cachedExactFP struct {
	fp [32]byte
	ok bool
}

func (r *req) decodedJSON() (interface{}, bool) {
	if r == nil {
		return nil, false
	}
	if !r.jsonDecoded {
		r.jsonDoc, r.jsonOK = decodeJSONDoc(r.body)
		r.jsonDecoded = true
	}
	return r.jsonDoc, r.jsonOK
}

func (r *req) recordedJSONDocFor(rec *models.HTTPReq) (interface{}, bool) {
	if rec == nil {
		return nil, false
	}
	if r != nil && r.lastRecReq == rec {
		return r.lastRecDoc, r.lastRecOK
	}
	doc, ok := recordedJSONDoc(rec)
	if r != nil {
		r.lastRecReq = rec
		r.lastRecDoc = doc
		r.lastRecOK = ok
	}
	return doc, ok
}

// cachedPlainBodyPrint returns bodyPrint(r.body, nil), computed at most once
// per live request.
func (r *req) cachedPlainBodyPrint() (uint64, bool) {
	if r == nil {
		return 0, false
	}
	if !r.plainPrintSet {
		r.plainPrintSum, r.plainPrintOK = bodyPrint(r.body, nil)
		r.plainPrintSet = true
	}
	return r.plainPrintSum, r.plainPrintOK
}

// cachedNoiseBodyPrint returns streamBodyPrintWithNoiseLookup(r.body, nl),
// cached on *req by bKey so a large body is hashed at most once per call.
func (r *req) cachedNoiseBodyPrint(bKey string, nl matcher.NoiseLookup) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	if r.noisePrintSet && r.noisePrintKey == bKey {
		return r.noisePrintSum, r.noisePrintOK
	}
	sum, ok := streamBodyPrintWithNoiseLookup(r.body, nl)
	r.noisePrintSet = true
	r.noisePrintKey = bKey
	r.noisePrintSum = sum
	r.noisePrintOK = ok
	return sum, ok
}

// cachedMaskedBodyPrint returns streamBodyPrintMasked(r.body, mask), cached on
// *req by mask.key so a large live body is hashed at most once per request per
// distinct mask across indexed admission, exactPrintCandidates, and boolOnly
// strict comparison.
func (r *req) cachedMaskedBodyPrint(mask *bodyNoiseMask) (uint64, bool) {
	if r == nil || mask == nil {
		return 0, false
	}
	key := mask.key
	if r.maskedPrintSet && r.maskedPrintKey == key {
		return r.maskedPrintSum, r.maskedPrintOK
	}
	if r.maskedPrintMore != nil {
		if e, ok := r.maskedPrintMore[key]; ok {
			return e.sum, e.ok
		}
	}
	sum, ok := streamBodyPrintMasked(r.body, mask)
	if !r.maskedPrintSet {
		r.maskedPrintSet = true
		r.maskedPrintKey = key
		r.maskedPrintSum = sum
		r.maskedPrintOK = ok
	} else {
		if r.maskedPrintMore == nil {
			r.maskedPrintMore = make(map[string]cachedMaskedPrint, 2)
		}
		r.maskedPrintMore[key] = cachedMaskedPrint{sum: sum, ok: ok}
	}
	return sum, ok
}

// cachedExactFingerprint computes exactRequestFingerprintBytesWithNoise once
// per (req, strictNoiseFPKey) so consumed-exact, exact-set, and repeat checks
// reuse one hash of the live body.
func (r *req) cachedExactFingerprint(n strictNoise) ([32]byte, bool) {
	if r == nil || r.url == nil {
		return [32]byte{}, false
	}
	nk, cacheable := strictNoiseFPKey(n)
	if cacheable {
		if r.exactFPSet && r.exactFPKey == nk {
			return r.exactFP, r.exactFPOK
		}
		if r.exactFPMore != nil {
			if e, ok := r.exactFPMore[nk]; ok {
				return e.fp, e.ok
			}
		}
	}
	cq, cqOK := canonicalQueryStringForFP(r.url.RawQuery, n.url)
	var (
		fp [32]byte
		ok bool
	)
	if cqOK {
		ct := ""
		if r.header != nil {
			ct = r.header.Get("Content-Type")
		}
		fp, ok = exactRequestFingerprintBytesWithNoise(r.method, r.url.Path, cq, ct, r.body, n)
	}
	if cacheable {
		if !r.exactFPSet {
			r.exactFPSet = true
			r.exactFPKey = nk
			r.exactFP = fp
			r.exactFPOK = ok
		} else {
			if r.exactFPMore == nil {
				r.exactFPMore = make(map[string]cachedExactFP, 2)
			}
			r.exactFPMore[nk] = cachedExactFP{fp: fp, ok: ok}
		}
	}
	return fp, ok
}

// sentBody is the body as the client sent it: what a hash of the payload
// it sent (x-amz-content-sha256) is a hash of.
func (r *req) sentBody() []byte {
	if r.encoded != nil {
		return r.encoded
	}
	return r.body
}

// matchDiag captures where the match cascade stopped when no mock matched, so
// the mismatch report can tell the user WHICH stage ruled everything out and
// diff the live request against the candidates that were still alive there —
// instead of the canned "headers or body differ".
type matchDiag struct {
	phase                 string         // models.MatchPhase* constant
	keptOnly              bool           // exact-URL schema matched only kept-for-repeats recordings (do not fall back to autoURLDynamic)
	strictSchemaCandidate bool           // ExactMatching miss had >=1 strict SchemaMatch survivor (blocks Pass-1 absent-header fallback)
	outsidePauseRefused   bool           // shared outside-of-test pause guard hard-refused this call (blocks Rule A second look)
	shapeBucketRefused    bool           // staging-scoped ShapeBucketIndex hard-refused this never-recorded call in O(1)
	candidates            int            // HTTP mocks considered
	schemaMatched         []*models.Mock // candidates alive after schema match (nil if none)
	// pool is the FULL set match() walked for this attempt (per-test mocks in
	// window + session mocks, filtered to HTTP) — the literal "compared set".
	// len(pool) == candidates by construction.
	//
	// It exists so the destination-scope diagnostic can answer "did anything
	// we compared even target this upstream?" on EVERY miss, including the
	// schema-survivor paths where buildHTTPMismatchReport deliberately does
	// not reload the pool (it diffs against the survivors instead). Without
	// it, an out-of-scope call whose method+path happens to schema-match an
	// application mock — the shared paths, /health, /metrics, /oauth/token,
	// on a different host — was the ONE case the diagnostic could not see,
	// and precisely the case where a closest-mock diff against another
	// upstream is most confusing.
	//
	// Carrying the slice out costs one pointer copy on the miss path and
	// changes nothing about matching: it is a reference to a set match() has
	// already finished with, attached to a struct only ever built on the
	// no-match return.
	pool []*models.Mock
	// variable is the evidence of a mock that fits the call but whose
	// variables do not hold (proven switch; see variables.go): the miss is
	// reported as that, whatever else the cascade found.
	variable *varProblem
	// live is where the live request went, set under the proven switch
	// (strict.go), so the report can name a destination that differs.
	live *destination
	// closest and differs are, under the proven switch, the recording the
	// strict comparison found closest to the call and the fields in which
	// it differs (strictServe): the report diffs against that, with those.
	closest *models.Mock
	differs []strictField
	// answered is, under exact serving, a stateful walk's miss: each
	// recording of the call the walk holds has answered (answeredSequence),
	// and the report says so, whatever else the cascade found.
	answered *answeredSequence
}

// match returns (matched, mock, diag, err). diag is non-nil only when
// matched is false and no error occurred. userBodyNoise carries the user's
// test.globalNoise body bucket (root-relative dotted paths, lowercased) so
// manual noise config participates in mock matching with the same vocabulary
// as response assertions.
func (h *HTTP) match(ctx context.Context, input *req, mockDb integrations.MockMemDb, headerNoise map[string][]string, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, schemaNoiseDetection bool, schemaNoiseStrict bool, statefulMocks bool, mockCorrelation bool) (bool, *models.Mock, *matchDiag, error) {
	return h.matchOf(ctx, input, mockDb, nil, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, statefulMocks, mockCorrelation)
}

// matchOf is match reading mockDb, held to the call from base
// (integrations.HoldToRound), or base itself: the strict pass's index of a
// staging generation is kept for base (strictIndexed). A nil base keeps none.
func (h *HTTP) matchOf(ctx context.Context, input *req, mockDb, base integrations.MockMemDb, headerNoise map[string][]string, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, schemaNoiseDetection bool, schemaNoiseStrict bool, statefulMocks bool, mockCorrelation bool) (bool, *models.Mock, *matchDiag, error) {
	return h.matchServing(ctx, nil, input, mockDb, base, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, statefulMocks, mockCorrelation)
}

// matchServing is matchOf for the match that serves the call (decodeHTTP's
// replay), noting in how, when it is not nil, how matchCascade served it
// (servedAs). The matcher's other reads of the store, which only diagnose a
// call (ownCall, answeredMatch), pass none, so nothing they match is
// reported as served.
func (h *HTTP) matchServing(ctx context.Context, how *servedAs, input *req, mockDb, base integrations.MockMemDb, headerNoise map[string][]string, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, schemaNoiseDetection bool, schemaNoiseStrict bool, statefulMocks bool, mockCorrelation bool) (bool, *models.Mock, *matchDiag, error) {
	ctx = context.WithValue(ctx, statefulMocksKey{}, statefulMocks)
	ctx = withHTTPMayServeState(ctx, mockDb, input, headerNoise, userBodyNoise, urlNoise)
	ok, stub, diag, err := h.matchCascade(ctx, how, input, mockDb, base, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseDetection, schemaNoiseStrict, statefulMocks, mockCorrelation)
	if errors.Is(err, errMayServeRefused) {
		ok, stub, err = false, nil, nil
		if diag == nil {
			diag = &matchDiag{phase: models.MatchPhaseStrict}
		}
	}
	if err == nil && ok && stub != nil && !isDryMatch(ctx) {
		h.recordLiveLoginForCI(ctx, input, liveDestination(ctx, input), mockDb, headerNoise)
		h.recordServedLoginResponseCookies(ctx, input, liveDestination(ctx, input), mockDb, stub, headerNoise)
	}
	if errors.Is(err, context.Canceled) && ctx.Err() == nil {
		// Only its client's end (admit) cancels a match its caller's
		// context still runs.
		err = errClientGone
	}
	if diag != nil && exactMatchingForCtx(ctx, mockDb) {
		// Under the proven switch a miss names where the call went too
		// (strict.go), so its report can name a destination that differs.
		live := liveDestination(ctx, input)
		diag.live = &live
	}
	if err == nil && integrations.HasCallOutcomeRecorder(mockDb) {
		if ok && stub != nil {
			integrations.RecordCallOutcome(mockDb, integrations.CallOutcomeEvent{
				Kind:     models.HTTP,
				Matched:  true,
				MockName: stub.Name,
			})
		} else if !ok {
			closest := ""
			if diag != nil && diag.closest != nil {
				closest = diag.closest.Name
			}
			integrations.RecordCallOutcome(mockDb, integrations.CallOutcomeEvent{
				Kind:                models.HTTP,
				Matched:             false,
				ClosestMock:         closest,
				ClosestResidentOnly: integrations.WindowMissAnnotation(mockDb, models.HTTP) != "",
			})
		}
	}
	return ok, stub, diag, err
}

// statefulMocksKey carries, on a match's context, whether stateful mocks are
// on for it (models.OutgoingOptions.DisableStatefulMocks), for updateMock.
type statefulMocksKey struct{}

// keepForRepeatsKey marks, on a claim's context, a match made by the
// exact-body pass, which may keep a per-test recording for its test's
// byte-identical repeats (updateMock).
type keepForRepeatsKey struct{}

// idVariedKey marks, on a claim's context, that the match bridged a different
// dynamic URL segment (e.g. a new UUID), so concurrent callers never race to
// double-serve the same open-test recording via KeepForRepeats.
type idVariedKey struct{}

// ownedKey carries, on a match's context, whether a per-test recording is the
// open test's own (openTestOwner), for updateMock.
type ownedKey struct{}

// storeKey carries, in a match's context, the store the match reads
// (storeOf), for a debug line of a pass that is handed the pool alone.
type storeKey struct{}

// storeBaseKey carries the unwrapped base MockMemDb (before HoldToRound /
// OwnRepeatRead wrappers) so clean session updates can advance cache revisions
// without invalidating on in-band UpdateUnFilteredMock calls.
type storeBaseKey struct{}

// openAtStopOnlyKey marks, on a match's context, decodeHTTP's last-resort
// fallback pass that considers only HTTP mocks recorded with Fault.OpenAtStop.
// When unset (every primary match), OpenAtStop mocks are left out of the
// candidate set so they never compete with or shadow answered mocks.
type openAtStopOnlyKey struct{}

func openAtStopOnly(ctx context.Context) bool {
	v, _ := ctx.Value(openAtStopOnlyKey{}).(bool)
	return v
}

type bucketRepeatableReadKey struct{}

func isBucketRepeatableRead(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(bucketRepeatableReadKey{}).(bool)
	return v
}

type bucketNarrowedKey struct{}

func isBucketNarrowed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(bucketNarrowedKey{}).(bool)
	return v
}

// absentHeaderFallbackOnlyKey marks, on a match's context, decodeHTTP's
// opt-in Pass-1 guarded absent-header-key fallback pass (off by default).
// It runs strictly AFTER primary strict passes (exact, dynamic-ID, giant
// coarse, env-rewrite, S12 background), AnswerRepeatRead, session
// tryReadThrough, and open-at-stop have all missed with zero strict schema
// survivors, and never under KEPLOY_PROVEN=1 or expectContinueRefusedOnly.
type absentHeaderFallbackOnlyKey struct{}

func absentHeaderFallbackOnly(ctx context.Context) bool {
	v, _ := ctx.Value(absentHeaderFallbackOnlyKey{}).(bool)
	return v
}

// isOpenAtStop reports whether m is a recording of a call still waiting for
// its answer when the recording stopped: for its first byte, or, with
// Fault.AfterHead, for the rest of its body after the head (and any BodyBytes
// delivered before the upstream went quiet), which m's response holds.
func isOpenAtStop(m *models.Mock) bool {
	if m == nil {
		return false
	}
	f := m.FaultOf()
	return f != nil && f.OpenAtStop
}

// filterOpenAtStop keeps only elements of mocks whose OpenAtStop state matches
// wantOpen.
func filterOpenAtStop(mocks []*models.Mock, wantOpen bool) []*models.Mock {
	var out []*models.Mock
	for _, m := range mocks {
		if m != nil && isOpenAtStop(m) == wantOpen {
			out = append(out, m)
		}
	}
	return out
}

// openAtStopIndex indexes HTTP recordings with Fault.OpenAtStop under a single
// constant key so hasOpenAtStopHTTPMocks can check presence in O(1) without
// scanning or caching pointers to per-test store views.
var openAtStopIndex = &integrations.MockIndex{Keys: openAtStopIndexKeys}

func openAtStopIndexKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.HTTP || !isOpenAtStop(m) {
		return nil
	}
	return []string{"1"}
}

// expectContinueRefusedOnlyKey marks, on a match's context, decodeHTTP's
// pre-continue headers-only probe that considers only HTTP mocks whose
// Expect: 100-continue handshake was refused with a final response (e.g. 413)
// so no request body was sent. When unset, refused mocks are excluded from
// primary post-body matching so they cannot shadow accepted uploads.
type expectContinueRefusedOnlyKey struct{}

func expectContinueRefusedOnly(ctx context.Context) bool {
	v, _ := ctx.Value(expectContinueRefusedOnlyKey{}).(bool)
	return v
}

// isExpectContinueRefused reports whether m is an HTTP mock recorded when the
// client sent Expect: 100-continue with a body and the server answered without
// sending 100 Continue (a final status >= 300 refusal, or an answer-before-body
// 2xx explicitly stamped with MetadataExpectContinueRefused).
func isExpectContinueRefused(m *models.Mock) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	if m.Spec.Metadata[models.MetadataExpectContinueRefused] == "true" {
		return true
	}
	// Compatibility fallback for older or hand-authored mocks that lack the
	// explicit metadata flag: Expect: 100-continue + positive Content-Length +
	// empty recorded body + final refusal status >= 300.
	if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.StatusCode < http.StatusMultipleChoices {
		return false
	}
	if len(m.Spec.HTTPReq.Body) > 0 || len(m.Spec.HTTPReq.BodyRaw) > 0 || m.Spec.HTTPReq.BodyRef.Path != "" || m.Spec.HTTPReq.Binary != "" {
		return false
	}
	var hasExpect100, hasPosCL bool
	for k, v := range m.Spec.HTTPReq.Header {
		switch strings.ToLower(k) {
		case "expect":
			hasExpect100 = hasToken([]byte(v), "100-continue")
		case "content-length":
			if n, err := contentLengthValue(strings.TrimSpace(v)); err == nil && n > 0 {
				hasPosCL = true
			}
		}
	}
	return hasExpect100 && hasPosCL
}

// sameExpectContinueFraming verifies that a live Expect: 100-continue request
// has the same body framing (chunked vs identical Content-Length, unless
// Content-Length is explicitly configured as header noise) as a refused mock.
// This prevents a small upload (Content-Length: 16) from matching a large
// refused mock (Content-Length: 65536) on the same path.
func sameExpectContinueFraming(input *req, m *models.Mock, headerNoise map[string][]string) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	clNoise := false
	for k, pats := range headerNoise {
		if strings.EqualFold(k, "content-length") && len(pats) == 0 {
			clNoise = true
			break
		}
	}
	liveTE := strings.ToLower(strings.TrimSpace(input.header.Get("Transfer-Encoding")))
	liveChunked := strings.Contains(liveTE, "chunked")
	liveCL := strings.TrimSpace(input.header.Get("Content-Length"))

	var recTE, recCL, recExpect string
	for k, v := range m.Spec.HTTPReq.Header {
		switch strings.ToLower(k) {
		case "transfer-encoding":
			recTE = strings.ToLower(strings.TrimSpace(v))
		case "content-length":
			recCL = strings.TrimSpace(v)
		case "expect":
			recExpect = strings.ToLower(strings.TrimSpace(v))
		}
	}
	// Go's http.ReadRequest strips Transfer-Encoding from req.Header on
	// accepted chunked requests (leaving both recTE and recCL empty while
	// Expect: 100-continue remains). Treat an Expect: 100-continue mock with
	// no Content-Length as chunked so accepted-then-refused chunked uploads
	// match framing identically to live chunked headers.
	recChunked := strings.Contains(recTE, "chunked") ||
		(recCL == "" && (m.Spec.Metadata[models.MetadataExpectContinueRefused] == "true" || strings.Contains(recExpect, "100-continue")))
	if liveChunked != recChunked {
		return false
	}
	if liveChunked || clNoise {
		return true
	}
	return liveCL == recCL
}

// filterHTTPExpectContinueRefused keeps only refused Expect: 100-continue HTTP
// mocks (not OpenAtStop) whose framing matches input.
func filterHTTPExpectContinueRefused(mocks []*models.Mock, input *req, headerNoise map[string][]string) []*models.Mock {
	var out []*models.Mock
	for _, m := range mocks {
		if m == nil || m.Kind != models.Kind(models.HTTP) || isOpenAtStop(m) || !isExpectContinueRefused(m) {
			continue
		}
		if !sameExpectContinueFraming(input, m, headerNoise) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// filterNotExpectContinueRefused drops refused Expect: 100-continue HTTP mocks
// from a candidate pool.
func filterNotExpectContinueRefused(mocks []*models.Mock) []*models.Mock {
	var out []*models.Mock
	for _, m := range mocks {
		if m != nil && !isExpectContinueRefused(m) {
			out = append(out, m)
		}
	}
	return out
}

// expectContinueRefusedIndex indexes refused Expect: 100-continue HTTP mocks
// under a constant key so hasExpectContinueRefusedHTTPMocks runs in O(1).
var expectContinueRefusedIndex = &integrations.MockIndex{Keys: expectContinueRefusedIndexKeys}

func expectContinueRefusedIndexKeys(m *models.Mock) []string {
	if !isExpectContinueRefused(m) || isOpenAtStop(m) {
		return nil
	}
	return []string{"1"}
}

// hasExpectContinueRefusedHTTPMocks reports whether mockDb currently holds at
// least one refused Expect: 100-continue HTTP mock.
func (h *HTTP) hasExpectContinueRefusedHTTPMocks(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if pr, ok1 := mockDb.(integrations.PerTestKeyRanger); ok1 {
		if sr, ok2 := mockDb.(integrations.SessionKeyReader); ok2 {
			found := false
			stop := func(*models.Mock) bool {
				found = true
				return false
			}
			if err := pr.RangePerTestMocksWithKey(expectContinueRefusedIndex, "1", stop); err == nil {
				if found {
					return true
				}
				if err := sr.RangeSessionMocksWithKey(expectContinueRefusedIndex, "1", stop); err == nil {
					if found {
						return true
					}
					if !integrations.ExactServing(mockDb) && !integrations.MockReplaySession(mockDb) && integrations.S12Background(mockDb) {
						for _, m := range integrations.Background(mockDb, models.HTTP) {
							if m != nil && !isOpenAtStop(m) && isExpectContinueRefused(m) {
								return true
							}
						}
					}
					return false
				}
			}
		}
	}
	if filtered, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		for _, m := range filtered {
			if m != nil && m.Kind == models.HTTP && !isOpenAtStop(m) && isExpectContinueRefused(m) {
				return true
			}
		}
	}
	//nolint:staticcheck // SA1019: union of startup + session is the intended reusable pool.
	if unfiltered, err := mockDb.GetSessionMocks(); err == nil {
		for _, m := range unfiltered {
			if m != nil && m.Kind == models.HTTP && !isOpenAtStop(m) && isExpectContinueRefused(m) {
				return true
			}
		}
	}
	if !integrations.ExactServing(mockDb) && integrations.S12Background(mockDb) {
		for _, m := range integrations.Background(mockDb, models.HTTP) {
			if m != nil && !isOpenAtStop(m) && isExpectContinueRefused(m) {
				return true
			}
		}
	}
	return false
}

// hasOpenAtStopHTTPMocks reports whether mockDb currently holds at least one
// HTTP mock recorded with Fault.OpenAtStop. On stores supporting keyed reads
// (every real MockManager and scoped view), it checks openAtStopIndex in O(1)
// with zero whole-store reads and zero pointer retention.
func (h *HTTP) hasOpenAtStopHTTPMocks(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if pr, ok1 := mockDb.(integrations.PerTestKeyRanger); ok1 {
		if sr, ok2 := mockDb.(integrations.SessionKeyReader); ok2 {
			found := false
			stop := func(*models.Mock) bool {
				found = true
				return false
			}
			if err := pr.RangePerTestMocksWithKey(openAtStopIndex, "1", stop); err == nil {
				if found {
					return true
				}
				if err := sr.RangeSessionMocksWithKey(openAtStopIndex, "1", stop); err == nil {
					return found
				}
			}
		}
	}
	if filtered, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		for _, m := range filtered {
			if m != nil && m.Kind == models.HTTP && isOpenAtStop(m) {
				return true
			}
		}
	}
	//nolint:staticcheck // SA1019: union of startup + session is the intended reusable pool.
	if unfiltered, err := mockDb.GetSessionMocks(); err == nil {
		for _, m := range unfiltered {
			if m != nil && m.Kind == models.HTTP && isOpenAtStop(m) {
				return true
			}
		}
	}
	return false
}

// openAtStopHTTPMocks returns all HTTP mocks recorded with Fault.OpenAtStop
// currently visible in mockDb, using openAtStopIndex when supported.
func (h *HTTP) openAtStopHTTPMocks(mockDb integrations.MockMemDb) []*models.Mock {
	if mockDb == nil {
		return nil
	}
	var out []*models.Mock
	if pr, ok1 := mockDb.(integrations.PerTestKeyRanger); ok1 {
		if sr, ok2 := mockDb.(integrations.SessionKeyReader); ok2 {
			collect := func(m *models.Mock) bool {
				if m != nil && m.Kind == models.HTTP && isOpenAtStop(m) {
					out = append(out, m)
				}
				return true
			}
			if err := pr.RangePerTestMocksWithKey(openAtStopIndex, "1", collect); err == nil {
				if err := sr.RangeSessionMocksWithKey(openAtStopIndex, "1", collect); err == nil {
					return out
				}
			}
			out = nil
		}
	}
	if filtered, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		for _, m := range filtered {
			if m != nil && m.Kind == models.HTTP && isOpenAtStop(m) {
				out = append(out, m)
			}
		}
	}
	//nolint:staticcheck // SA1019: union of startup + session is the intended reusable pool.
	if unfiltered, err := mockDb.GetSessionMocks(); err == nil {
		for _, m := range unfiltered {
			if m != nil && m.Kind == models.HTTP && isOpenAtStop(m) {
				out = append(out, m)
			}
		}
	}
	return out
}

// openAtStopOutranksAsyncEpoch reports whether mockDb holds an open-at-stop
// HTTP mock that specifically matches input better than an async poll lane's
// currently effective epochMock — either because epochMock is for a different
// method/path while an open-at-stop mock matches input's exact method, path,
// and non-keploy query parameters, or because both share method+path and the
// open-at-stop mock strictly outranks epochMock on at least one non-noise
// header, query parameter, or body. Identical answered twins keep winning
// (returns false).
func (h *HTTP) openAtStopOutranksAsyncEpoch(ctx context.Context, input *req, epochMock *models.Mock, mockDb integrations.MockMemDb, headerNoise map[string][]string) bool {
	if input == nil || input.url == nil || epochMock == nil || epochMock.Spec.HTTPReq == nil || !h.hasOpenAtStopHTTPMocks(mockDb) {
		return false
	}
	openMocks := h.openAtStopHTTPMocks(mockDb)
	if len(openMocks) == 0 {
		return false
	}
	epochReq := epochMock.Spec.HTTPReq
	if _, err := parseRecordedURL(epochReq.URL); err == nil && string(epochReq.Method) == input.method && openAtStopPathMatches(rawURLPathOnly(epochReq.URL), input.url.EscapedPath(), epochMock.Noise) {
		cands := make([]*models.Mock, 0, len(openMocks)+1)
		cands = append(cands, openMocks...)
		cands = append(cands, epochMock)
		return shouldHoldOpenAtStopRearmFor(input, cands, headerNoise, exactMatchingForCtx(ctx, mockDb))
	}
	liveQ := input.url.Query()
	for _, op := range openMocks {
		if op.Spec.HTTPReq == nil || string(op.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if _, uerr := parseRecordedURL(op.Spec.HTTPReq.URL); uerr != nil || !openAtStopPathMatches(rawURLPathOnly(op.Spec.HTTPReq.URL), input.url.EscapedPath(), op.Noise) {
			continue
		}
		if nonKeployQueryEqualWithRedacted(liveQ, queryOf(op.Spec.HTTPReq), op.Noise) && op.Spec.HTTPReq.Body == string(input.body) {
			return true
		}
	}
	return false
}

func openAtStopPathMatches(mockRawPath, liveRawPath string, mockNoise []string) bool {
	if mockRawPath == liveRawPath {
		return true
	}
	_, ok := pathSegmentsMatchRedacted(mockRawPath, liveRawPath, nil, mockNoise)
	return ok
}

func nonKeployQueryEqualWithRedacted(live, rec url.Values, recNoise []string) bool {
	seen := make(map[string]struct{}, len(live)+len(rec))
	for k := range live {
		if !strings.HasPrefix(strings.ToLower(k), "keploy") {
			seen[k] = struct{}{}
		}
	}
	for k := range rec {
		if !strings.HasPrefix(strings.ToLower(k), "keploy") {
			seen[k] = struct{}{}
		}
	}
	for k := range seen {
		lv, rv := live.Get(k), rec.Get(k)
		if lv == rv {
			continue
		}
		if redactedURLValueMatches(recNoise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: k}, rv, lv) {
			continue
		}
		return false
	}
	return true
}

// shouldHoldOpenAtStopRearmFrom reports whether an open-at-stop HTTP recording
// of the same method and path in candidates strictly outranks every answered
// recording on that method and path for input: for each answered candidate,
// the open-at-stop recording differs on at least one non-noise header, query
// parameter, or body, and agrees with the live request on every such differing
// field. When true, primary matching yields a miss so decodeHTTP's open-at-stop
// fallback holds the re-armed watch instead of re-serving a stale boot/session
// answer. Operates purely on already-read candidate slices (zero store reads).
func shouldHoldOpenAtStopRearmFrom(input *req, candidates []*models.Mock, headerNoise map[string][]string) bool {
	return shouldHoldOpenAtStopRearmFor(input, candidates, headerNoise, provenswitch.ExactMatching())
}

func shouldHoldOpenAtStopRearmFor(input *req, candidates []*models.Mock, headerNoise map[string][]string, exact bool) bool {
	if input == nil || input.url == nil || len(candidates) < 2 {
		return false
	}
	hasOpen := false
	for _, m := range candidates {
		if m != nil && m.Kind == models.HTTP && isOpenAtStop(m) {
			hasOpen = true
			break
		}
	}
	if !hasOpen {
		return false
	}
	var open, answered []*models.Mock
	for _, m := range candidates {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if _, err := parseRecordedURL(m.Spec.HTTPReq.URL); err != nil || !openAtStopPathMatches(rawURLPathOnly(m.Spec.HTTPReq.URL), input.url.EscapedPath(), m.Noise) {
			continue
		}
		if isOpenAtStop(m) {
			open = append(open, m)
		} else {
			answered = append(answered, m)
		}
	}
	if len(open) == 0 || len(answered) == 0 {
		return false
	}
	ignoreHdr := make(map[string]bool, len(headerNoise)+16)
	for k := range flakyHeaderNoiseFor(exact) {
		ignoreHdr[strings.ToLower(k)] = true
	}
	for k := range headerNoise {
		ignoreHdr[strings.ToLower(k)] = true
	}
	ignoreHdr["host"] = true
	ignoreHdr["content-length"] = true
	ignoreHdr["connection"] = true
	ignoreHdr["accept-encoding"] = true

	valueOnly := make(map[string]bool, len(models.FlakyValueOnlyHeaders))
	for k := range flakyValueOnlyHeaderNoiseFor(false) {
		lk := strings.ToLower(k)
		if !ignoreHdr[lk] {
			valueOnly[lk] = true
		}
	}

	liveHdr := make(map[string]string, len(input.header))
	for k, vals := range input.header {
		lk := strings.ToLower(k)
		if ignoreHdr[lk] {
			continue
		}
		if valueOnly[lk] {
			liveHdr[lk] = "\x00present"
			continue
		}
		liveHdr[lk] = strings.Join(vals, ",")
	}
	liveQ := input.url.Query()
	liveBody := string(input.body)

	for _, op := range open {
		outranksAll := true
		for _, ans := range answered {
			if !openAtStopOutranksAnswered(liveHdr, liveQ, liveBody, op.Spec.HTTPReq, ans.Spec.HTTPReq, op.Noise, ans.Noise, ignoreHdr, valueOnly) {
				outranksAll = false
				break
			}
		}
		if outranksAll {
			return true
		}
	}
	return false
}

func openAtStopOutranksAnswered(liveHdr map[string]string, liveQ url.Values, liveBody string, openReq, ansReq *models.HTTPReq, openNoise, ansNoise []string, ignoreHdr, valueOnly map[string]bool) bool {
	openHdr := normalizedNonNoiseHeaders(openReq.Header, ignoreHdr, valueOnly)
	ansHdr := normalizedNonNoiseHeaders(ansReq.Header, ignoreHdr, valueOnly)
	seenHdr := make(map[string]struct{}, len(openHdr)+len(ansHdr))
	for k := range openHdr {
		seenHdr[k] = struct{}{}
	}
	for k := range ansHdr {
		seenHdr[k] = struct{}{}
	}
	sawDiff := false
	for k := range seenHdr {
		ov, av := openHdr[k], ansHdr[k]
		if ov == av {
			continue
		}
		sawDiff = true
		if liveHdr[k] != ov {
			return false
		}
	}

	openQ := queryOf(openReq)
	ansQ := queryOf(ansReq)
	seenQ := make(map[string]struct{}, len(openQ)+len(ansQ))
	for k := range openQ {
		if !strings.HasPrefix(strings.ToLower(k), "keploy") {
			seenQ[k] = struct{}{}
		}
	}
	for k := range ansQ {
		if !strings.HasPrefix(strings.ToLower(k), "keploy") {
			seenQ[k] = struct{}{}
		}
	}
	for k := range seenQ {
		ov, av := openQ.Get(k), ansQ.Get(k)
		if ov == av {
			continue
		}
		lv := liveQ.Get(k)
		site := URLRedactionSite{Kind: URLRedactionQueryParam, Name: k}
		openMatches := ov == lv || redactedURLValueMatches(openNoise, site, ov, lv)
		ansMatches := av == lv || redactedURLValueMatches(ansNoise, site, av, lv)
		if ansMatches && av == lv && ov != lv {
			return false
		}
		if openMatches && ansMatches && ov != lv && av != lv {
			continue
		}
		sawDiff = true
		if !openMatches {
			return false
		}
	}

	if openReq.Body != ansReq.Body {
		sawDiff = true
		if liveBody != openReq.Body {
			return false
		}
	}
	return sawDiff
}

func normalizedNonNoiseHeaders(hdr map[string]string, ignoreHdr, valueOnly map[string]bool) map[string]string {
	out := make(map[string]string, len(hdr))
	for k, v := range hdr {
		lk := strings.ToLower(k)
		if ignoreHdr[lk] {
			continue
		}
		if valueOnly[lk] {
			out[lk] = "\x00present"
			continue
		}
		out[lk] = v
	}
	return out
}

// filterHTTPPrimary keeps only HTTP mocks that are not OpenAtStop and not
// refused Expect: 100-continue exchanges: the primary candidate set for
// post-body matching.
func filterHTTPPrimary(mocks []*models.Mock) []*models.Mock {
	allPrimary := true
	for _, mock := range mocks {
		if mock == nil || mock.Kind != models.Kind(models.HTTP) || isOpenAtStop(mock) || isExpectContinueRefused(mock) {
			allPrimary = false
			break
		}
	}
	if allPrimary {
		return mocks[:len(mocks):len(mocks)]
	}
	httpMocks := make([]*models.Mock, 0, len(mocks))
	for _, mock := range mocks {
		if mock == nil || mock.Kind != models.Kind(models.HTTP) || isOpenAtStop(mock) || isExpectContinueRefused(mock) {
			continue
		}
		httpMocks = append(httpMocks, mock)
	}
	return httpMocks
}

// filterHTTPOpenAtStop keeps only HTTP mocks recorded with Fault.OpenAtStop:
// the last-resort fallback candidate set when no primary mock matches.
func filterHTTPOpenAtStop(mocks []*models.Mock) []*models.Mock {
	var httpMocks []*models.Mock
	for _, mock := range mocks {
		if mock == nil || mock.Kind != models.Kind(models.HTTP) || !isOpenAtStop(mock) {
			continue
		}
		httpMocks = append(httpMocks, mock)
	}
	return httpMocks
}

// storeOf is the store ctx's match reads; nil for none.
func storeOf(ctx context.Context) integrations.MockMemDb {
	db, _ := ctx.Value(storeKey{}).(integrations.MockMemDb)
	return db
}

// openTestOwner returns whether a mock is the open test's own recording, as
// the store tells it (integrations.TestOwner), from whichever pool it is
// served; a store that does not tell owns the mocks of the per-test pool it
// serves for the test (perTest). A test's rules for its recordings, consumed
// once served or kept for its byte-identical repeats, and a cursor that starts
// over with each test, apply to its own only; every other recording, as with
// no test open, is served as a reusable one. For one match's goroutine.
func openTestOwner(mockDb integrations.MockMemDb, perTest []*models.Mock) func(*models.Mock) bool {
	if o, tells := mockDb.(integrations.TestOwner); tells {
		return o.OwnedByOpenTest
	}
	var pool map[*models.Mock]struct{}
	return func(m *models.Mock) bool {
		if pool == nil {
			pool = make(map[*models.Mock]struct{}, len(perTest))
			for _, p := range perTest {
				pool[p] = struct{}{}
			}
		}
		_, in := pool[m]
		return in
	}
}

// ownedBy is the owner a match's context carries (openTestOwner); a claim made
// outside the cascade, which sets none, owns its per-test recordings.
func ownedBy(ctx context.Context) func(*models.Mock) bool {
	if own, ok := ctx.Value(ownedKey{}).(func(*models.Mock) bool); ok {
		return own
	}
	return func(*models.Mock) bool { return true }
}

// matchCascade is match without its proven-switch report additions.
type exactMatchingCtxKey struct{}
type outsideTestCtxKey struct{}

// withExactMatching pins the ONE call-start exact-vs-released decision on ctx
// so every downstream matcher, excusal collector, and mismatch report shares
// the same decision even if a test opens or closes mid-call.
func withExactMatching(ctx context.Context, exact bool) context.Context {
	return context.WithValue(ctx, exactMatchingCtxKey{}, exact)
}

func exactMatchingPinned(ctx context.Context) (bool, bool) {
	if ctx == nil {
		return false, false
	}
	v, ok := ctx.Value(exactMatchingCtxKey{}).(bool)
	return v, ok
}

// withOutsideTest pins the call-start outside-of-test view decision explicitly
// on ctx so matchCascade never infers outside-of-test state from exact==false
// alone.
func withOutsideTest(ctx context.Context, outside bool) context.Context {
	return context.WithValue(ctx, outsideTestCtxKey{}, outside)
}

func outsideTestPinned(ctx context.Context) (bool, bool) {
	if ctx == nil {
		return false, false
	}
	v, ok := ctx.Value(outsideTestCtxKey{}).(bool)
	return v, ok
}

// exactMatchingForCtx returns the pinned call-start exact decision on ctx when
// present, falling back to exactMatchingFor(db) for direct callers.
func exactMatchingForCtx(ctx context.Context, db integrations.MockMemDb) bool {
	if v, ok := exactMatchingPinned(ctx); ok {
		return v
	}
	return exactMatchingFor(db)
}

// isHTTPOutsideTestWithCache reports whether db is outside every open test
// using h.outsidePoolIx to avoid uncached full-pool scans on scoped mock
// replay stores when no exact SequenceView is active.
func (h *HTTP) isHTTPOutsideTestWithCache(db, base integrations.MockMemDb) bool {
	if provenswitch.On() || db == nil {
		return false
	}
	if t, ok := db.(integrations.TrackerAheadTeller); ok && t.TrackerAhead() {
		return false
	}
	if v, ok := db.(integrations.OutsideTestViewer); ok {
		if outside, decided := v.OutsideTestView(); decided {
			return outside
		}
	}
	if base != nil {
		if v, ok := base.(integrations.OutsideTestViewer); ok {
			if outside, decided := v.OutsideTestView(); decided {
				return outside
			}
		}
	}
	if sv, exact := integrations.SequenceViewOf(db); exact {
		return sv.Test == ""
	}
	if entry := h.outsidePoolIx.lookup(base, db); entry != nil {
		return entry.ok
	}
	return false
}

// httpStoreExactMatching reports whether strict exact matching is armed for db:
//   - If db implements integrations.ExactMatchingReader (such as MockManager or
//     scopedMockDb), asks integrations.ExactMatching(db) so SetExactMatching(false)
//     relaxes HTTP to released selection in every mode.
//   - Otherwise (bare unit-test MockMemDb stubs that do not implement
//     ExactMatchingReader), falls back to provenswitch.ExactMatching().
//
// Serving a masked dependency answer never disables exact matching.
func httpStoreExactMatching(db integrations.MockMemDb) bool {
	if db != nil {
		if _, hasReader := db.(integrations.ExactMatchingReader); hasReader {
			return integrations.ExactMatching(db)
		}
	}
	return provenswitch.ExactMatching()
}

func (h *HTTP) exactMatchingForCtxWithCache(ctx context.Context, db, base integrations.MockMemDb) bool {
	if v, ok := exactMatchingPinned(ctx); ok {
		return v
	}
	return httpStoreExactMatching(db) && !h.isHTTPOutsideTestWithCache(db, base)
}

// isHTTPOutsideTest reports whether db is outside every open test: either
// integrations.OutsideTestView(db) is true or the store's OutsideTestPool
// explicitly returns ok=true for models.HTTP (such as keploy mock replay on a
// scoped SDK suite outside any open test scope).
func isHTTPOutsideTest(db integrations.MockMemDb) bool {
	if provenswitch.On() {
		return false
	}
	if integrations.OutsideTestView(db) {
		return true
	}
	return integrations.IsOutsideTest(db)
}

// exactMatchingFor reports whether strict exact matching governs this call.
// Calls outside every open test (isHTTPOutsideTest(db) == true) and calls on a
// store where exact matching is disarmed (SetExactMatching(false)) run the
// released selection itself (laxPasses + SchemaMatch) rather than strict exact
// matching. Serving a masked dependency answer never disables exact matching.
func exactMatchingFor(db integrations.MockMemDb) bool {
	return httpStoreExactMatching(db) && !isHTTPOutsideTest(db)
}

// strictHeaderNoiseFrom strips released-only flaky header noise (headers that
// FlakyPresenceExcusedHeaderNoise excuses on main but
// ProvenFlakyPresenceExcusedHeaderNoise does not excuse in strict mode, such as
// x-amz-content-sha256) while keeping all user-configured header noise and
// strict flaky headers.
func strictHeaderNoiseFrom(headerNoise map[string][]string) map[string][]string {
	if len(headerNoise) == 0 {
		return nil
	}
	releasedOnly := models.FlakyPresenceExcusedHeaderNoise()
	strictFlaky := models.ProvenFlakyPresenceExcusedHeaderNoise()
	out := make(map[string][]string, len(headerNoise))
	for k, v := range headerNoise {
		lk := strings.ToLower(k)
		if len(v) == 0 {
			if _, inRel := releasedOnly[lk]; inRel {
				if _, inStrict := strictFlaky[lk]; !inStrict {
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}

// strictValueOnlyHeaderSet builds the map[string]bool of strict value-only
// flaky headers (matching newRequestNoiseFor(..., true).HeaderValueOnly).
var (
	strictValueOnlyHeadersOnce sync.Once
	strictValueOnlyHeaders     map[string]bool
)

func strictValueOnlyHeaderSet() map[string]bool {
	strictValueOnlyHeadersOnce.Do(func() {
		raw := flakyValueOnlyHeaderNoiseFor(true)
		if len(raw) == 0 {
			return
		}
		out := make(map[string]bool, len(raw))
		for k := range raw {
			out[strings.ToLower(k)] = true
		}
		strictValueOnlyHeaders = out
	})
	return strictValueOnlyHeaders
}

// noteOutsideTestServe emits ONE Info notice per test set the first time an
// outside-of-test call is answered by a NON-EXACT released fallback under
// ExactMatching() (exact matches outside a test log Debug only and never
// consume the one-per-set notice or hide the first real non-exact fallback).
// Every subsequent serve logs at Debug with the mock name.
// outsideRawRequestExact reports whether input and served match byte-for-byte
// on method, path/query, body, and all non-ignored headers with zero
// allocations so exact outside-of-test serves skip allocating strictDiff.
func outsideRawRequestExact(input *req, served *models.Mock) bool {
	if input == nil || served == nil || served.Spec.HTTPReq == nil {
		return false
	}
	r := served.Spec.HTTPReq
	if string(r.Method) != input.method {
		return false
	}
	if len(served.Spec.Clocks) > 0 || len(served.Spec.Variables) > 0 {
		return false
	}
	if !bytes.Equal(recordedBody(r), input.body) {
		return false
	}
	recPath, recQuery := recordedStrictURL(served)
	if input.url == nil || recPath != input.url.Path {
		return false
	}
	if len(recQuery) != 0 || input.url.RawQuery != "" {
		if !outsideEqualQueryValues(recQuery, input.url.Query()) {
			return false
		}
	}
	for k, rv := range r.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") {
			continue
		}
		lvs := input.header.Values(k)
		if len(lvs) == 0 {
			return false
		}
		if models.IsRequestMeaningHeader(lk) {
			lv := lvs[0]
			if len(lvs) > 1 {
				lv = strings.Join(lvs, ",")
			}
			if !models.RequestMeaningHeaderEqual(lk, rv, lv) {
				return false
			}
		} else if isHTTPBucketSelectorHeader(lk, nil) {
			lv := strings.TrimSpace(strings.Join(lvs, ","))
			if strings.TrimSpace(rv) != lv {
				return false
			}
		}
	}
	for k := range input.header {
		lk := strings.ToLower(k)
		if !models.IsRequestMeaningHeader(lk) && !isHTTPBucketSelectorHeader(lk, nil) {
			continue
		}
		if !outsideHasHeaderKeyCI(r.Header, lk) {
			return false
		}
	}
	return true
}

func outsideEqualQueryValues(a, b url.Values) bool {
	if len(a) != len(b) {
		return false
	}
	for k, vs := range a {
		bvs, ok := b[k]
		if !ok || len(vs) != len(bvs) {
			return false
		}
		for i := range vs {
			if vs[i] != bvs[i] {
				return false
			}
		}
	}
	return true
}

func outsideHasHeaderKeyCI(hdr map[string]string, lowerKey string) bool {
	for k := range hdr {
		if strings.EqualFold(k, lowerKey) {
			return true
		}
	}
	return false
}

func (h *HTTP) noteOutsideTestServe(ctx context.Context, input *req, mockDb integrations.MockMemDb, served *models.Mock, headerNoise, userBodyNoise map[string][]string, urlNoise []string, nonConsuming bool) {
	if served != nil {
		bumpHTTPRefusalCacheVersion(mockDb)
	}
	if isOutsideLoginBodyRoute(input) {
		if liveP := extractLoginBodyPrincipal(input.body); liveP != "" {
			if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
				tr.noteBodyLoginPrincipal(loginBodyRouteKey(input), liveP)
			}
		}
	}
	if !nonConsuming && served != nil {
		if st := servedInReplayFor(mockDb); st != nil {
			if isNarrowOutsideHTTPWrite(input) {
				st.recordServedWithDateSig(served.Name, "")
				st.recordWordClaim(ctx, mockDb, input, served)
			}
			if outsideRawRequestExact(input, served) ||
				(mockMatchesExactPathAndQuery(input, served) && bytes.Equal(bytes.TrimSpace(input.body), bytes.TrimSpace(recordedBody(served.Spec.HTTPReq)))) {
				st.recordServedOwnExact(served.Name)
			}
		}
	}
	if h.Logger == nil || served == nil {
		return
	}
	var pairs *models.HeaderPreferencePairs
	hasPairStore := integrations.HasHeaderPreferencePairStore(mockDb)
	if hasPairStore {
		pairs = integrations.HeaderPreferencePairsFor(mockDb)
		if pairs == nil {
			// Moved heldScope or fail-closed dry-match store (answeredOnly):
			// do not emit a spurious notice.
			return
		}
	}
	// Zero-allocation fast path: when the call matched byte-for-byte on method,
	// URL, body, and headers, it is guaranteed exact without building strictDiff.
	if outsideRawRequestExact(input, served) {
		if ce := h.Logger.Check(zap.DebugLevel, "http: call outside every test answered exactly by released selection"); ce != nil {
			ce.Write(zap.String("mock", served.Name))
		}
		return
	}
	// Evaluate strictDiff with strict header noise (stripping released-only
	// flaky extras added outside a test) so a call served only because of
	// released flaky-header noise still emits the one-per-set Info notice.
	strictIn := *input
	strictIn.headerValueOnly = strictValueOnlyHeaderSet()
	strictN := h.newStrictNoiseFor(ctx, &strictIn, strictHeaderNoiseFrom(headerNoise), userBodyNoise, urlNoise).withSources(mockDb)
	strictN.strictMissingOnly = true
	diffs := strictDiff(ctx, &strictIn, liveDestination(ctx, &strictIn), served, strictN)
	if len(diffs) == 0 {
		h.Logger.Debug("http: call outside every test answered exactly by released selection",
			zap.String("mock", served.Name))
		return
	}
	if lf, okLogin := httpLoginRenewalAllowed(mockDb, &strictIn, served, diffs, nil); okLogin {
		integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     integrations.UncertainKindChangedValue,
			MockName: served.Name,
			Field:    lf,
			Reason:   "renewed login token",
		})
	}
	first := false
	if hasPairStore {
		first = pairs.EmitOutsideTestNoticeOnce()
	} else {
		first = h.outsideFallbackOnce.CompareAndSwap(false, true)
	}
	if first {
		h.Logger.Info("http: call outside every test answered by released selection",
			zap.String("mock", served.Name))
		return
	}
	h.Logger.Debug("http: call outside every test answered by released selection",
		zap.String("mock", served.Name))
}

func (h *HTTP) matchCascade(ctx context.Context, how *servedAs, input *req, mockDb, base integrations.MockMemDb, headerNoise map[string][]string, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, schemaNoiseDetection bool, schemaNoiseStrict bool, statefulMocks bool, mockCorrelation bool) (resMatched bool, resServed *models.Mock, resDiag *matchDiag, resErr error) {
	if base != nil {
		ctx = context.WithValue(ctx, storeBaseKey{}, base)
	}
	var bucketPreRes string
	var failedBucketPreRes []string
	defer func() {
		claims := httpBucketWriteClaimsFor(mockDb)
		for _, prev := range failedBucketPreRes {
			if !resMatched || resServed == nil || resServed.Name != prev {
				claims.unreserve(prev)
			}
		}
		if bucketPreRes != "" && (!resMatched || resServed == nil || resServed.Name != bucketPreRes) {
			claims.unreserve(bucketPreRes)
		}
		// Remember verified outside-every-test lock renewals once served so
		// renewal N+1 can wrap cleanly after all N unused renewals are spent.
		if resMatched && resServed != nil && resErr == nil && !isDryMatch(ctx) &&
			!openAtStopOnly(ctx) && !expectContinueRefusedOnly(ctx) && !absentHeaderFallbackOnly(ctx) &&
			isHTTPLockRenewalCall(input) &&
			!integrations.OwnedByOpenTest(mockDb, resServed) &&
			integrations.IsOutsideEveryTestRecording(mockDb, resServed) &&
			isHTTPDataFreeWrite(input, resServed) {
			key := httpLockRenewalWrapKeyFor(input, liveDestination(ctx, input))
			httpLockRenewalWrapCacheFor(mockDb).record(key, resServed)
		}
	}()
	ctx = withOutsideReadQueryCache(ctx, &outsideRecordedSetQueryCache{})
	// Hold the in-flight window guard from before EnsureWindowCohort /
	// pool read until the consume settles or misses.
	defer integrations.BeginWindowCall(mockDb)()

	// App-start (BeforeFirstTest) keyed fast path via shared StartServe:
	// runs BEFORE ensureHTTPWindowCohort so differing startup calls resolve in
	// O(1) disk loads without eagerly loading 2k-30k cohort mocks from disk.
	ssDb := base
	if ssDb == nil {
		ssDb = mockDb
	}
	if !openAtStopOnly(ctx) && !expectContinueRefusedOnly(ctx) && !absentHeaderFallbackOnly(ctx) &&
		!envrewrite.Active(ctx) && !schemaNoiseStrict && !isDryMatch(ctx) &&
		!httpCompareBypassFastPaths.Load() &&
		len(urlNoise) == 0 && len(userBodyNoise) == 0 && isHTTPBeforeFirstTest(ssDb) {
		ssStrict := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(ssDb)
		if ssHit, ssNoMatch, ssServed, ssErr := h.tryHTTPStartServe(ctx, input, ssDb, ssStrict, headerNoise, userBodyNoise, urlNoise); ssErr != nil {
			return false, nil, nil, ssErr
		} else if ssHit && ssServed != nil {
			return true, ssServed, nil, nil
		} else if ssNoMatch {
			return false, nil, &matchDiag{phase: models.MatchPhaseStrict}, nil
		}
	}

	// Admit the full exact pathKey + coarse idKey(method, path) cohort
	// (or auto-pin HTTP/1 when urlNoise is active) before ANY HTTP pass
	// (strictIndexed, keyedExactBody, keyedLaxRead, keyedStrictRead, cursorPick).
	httpWinKeys, err := h.ensureHTTPWindowCohort(ctx, mockDb, input, urlNoise)
	if err != nil {
		return false, nil, nil, err
	}
	exactWinKey, coarseWinKey, bodyWinKey := splitHTTPWindowKeys(httpWinKeys)
	exactGiant := exactWinKey != "" && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, exactWinKey)
	coarseGiant := coarseWinKey != "" && coarseWinKey != exactWinKey && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, coarseWinKey)
	bodyGiant := bodyWinKey != "" && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, bodyWinKey)
	giantHTTP := exactGiant || coarseGiant

	// Mock-noise engine for this match, built from HTTP's own adapter so it is
	// ALWAYS present. keploy.yml request-body patterns (PatternDrift) are a user
	// feature that must hold whether or not schema-noise detection/strict are on,
	// so the engine cannot come from ctx (the proxy attaches none when both noise
	// flags are off) — it is built here, like main, with the flags gating only
	// learning and strict enforcement. The per-call schemaNoiseDetection turns
	// learning OFF for THIS match (never on): the proven-switch fallback and the
	// dry own/extra-call matches pass false because record's learn step is the
	// one noise learner. Other parsers (MySQL) read the proxy's ctx-attached
	// engine via EngineFrom; HTTP's match path is also driven directly in tests
	// with no ctx engine, so it owns its construction from the same adapter.
	// h.MockNoise() (not the httpNoiseAdapter{} literal) so the declaration and
	// the use stay one source of truth; it never returns nil for HTTP, so New
	// cannot be handed a nil adapter here.
	var noiseEngine *mocknoise.Engine

	// Under the proven switch no path segment or query value is relaxed for
	// its shape (design v14 row S1): what may differ between record and
	// replay is declared or learned, never guessed from how it looks. (The
	// variable and strict passes answer every call before the passes below;
	// this holds if one is ever reached under the switch.)
	exactMatch := h.exactMatchingForCtxWithCache(ctx, mockDb, base)
	outsideTest, hasOTPin := outsideTestPinned(ctx)
	if !hasOTPin {
		outsideTest = !exactMatch && h.isHTTPOutsideTestWithCache(mockDb, base)
		ctx = withOutsideTest(ctx, outsideTest)
	}
	if _, hasPin := exactMatchingPinned(ctx); !hasPin {
		ctx = withExactMatching(ctx, exactMatch)
	}
	var strict strictNoise
	if exactMatch {
		autoURLDynamic = false
		strict = h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
		strict.noiseStrict = schemaNoiseStrict
		if schemaNoiseDetection && !schemaNoiseStrict {
			if noiseEngine == nil {
				noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
			}
			strict.noiseEngine = noiseEngine
			strict.userBodyNoiseRaw = userBodyNoise
		}
	}

	// reread: a claim through the strict pass's index failed (another call
	// took the recording first): the call reads the store itself from then
	// on, so a recording the index still lists and the store no longer hands
	// out is never chosen again.
	reread := false
	openOnly := openAtStopOnly(ctx)
	refusedOnly := expectContinueRefusedOnly(ctx)
	fallbackOnly := absentHeaderFallbackOnly(ctx)
	if fallbackOnly {
		if provenswitch.On() || openOnly || refusedOnly || !integrations.TolerateAbsentHeaderKeysFor(mockDb) {
			return false, nil, nil, nil
		}
		autoURLDynamic = false
	}
	if refusedOnly {
		autoURLDynamic = false
	}
	// endTurn ends the call's turn (admit), taken once, before the first pass
	// that reads every recording's body.
	var endTurn func()
	defer func() {
		if endTurn != nil {
			endTurn()
		}
	}()
	envActive := envrewrite.Active(ctx)
	const maxMatchCascadeAttempts = 16
	var failedSingleBucketClaims map[string]struct{}
	attempts := 0
	for {
		attempts++
		if attempts > 1 {
			noteHTTPStartHerdNonShareable(ctx)
		}
		if ctx.Err() != nil {
			return false, nil, nil, ctx.Err()
		}
		if attempts > maxMatchCascadeAttempts {
			return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true}, nil
		}

		// Under the proven switch a call the variable pass or the strict
		// pass finds through the staging generation's index is answered from
		// it, as from the read below (strictIndexed); a miss, and a call a
		// recording with variables answers but cannot serve (an answered
		// stateful walk, a refused render or bind), reads the store.
		var indexedNoFitsGen, indexedNoConsumedGen uint64
		if !openOnly && !refusedOnly && !fallbackOnly && !giantHTTP && exactMatch && base != nil && !reread {
			nextCtx, served, retry, noFitsGen, noConsumedGen, err := h.strictIndexedAdmit(ctx, input, mockDb, base, strict, headerNoise, userBodyNoise, urlNoise, statefulMocks, true, &endTurn)
			ctx = nextCtx
			if err != nil {
				return false, nil, nil, err
			}
			if retry {
				reread = true
				continue
			}
			if served != nil {
				return true, served, nil, nil
			}
			indexedNoFitsGen = noFitsGen
			indexedNoConsumedGen = noConsumedGen
		}

		// When outside a test and the store exposes OutsideTestPool(db, models.HTTP),
		// check ahead recordings ONLY for true exact equality (including exact
		// login-header values, never rotating or binding HeaderPreferencePairs onto
		// ahead and never feeding ahead into keyedExactBody/keyedLaxRead/giantHTTP/
		// laxPasses), and then serve released selection strictly from pool without ahead.
		var (
			otSnap    *outsidePoolEntry
			otPool    []*models.Mock
			otAhead   []*models.Mock
			hasOTPool bool
		)
		if outsideTest && !fallbackOnly {
			if giantHTTP {
				otSnap = h.outsidePoolIx.lookupStructural(base, mockDb)
			} else {
				otSnap = h.outsidePoolIx.lookup(base, mockDb)
			}
			if otSnap != nil && otSnap.ok {
				otPool = otSnap.allRaw
				otAhead = otSnap.ahead
				hasOTPool = true
			}
			if hasOTPool && len(otAhead) > 0 {
				liveAhead := FilterHTTPMocks(filterOutsideBucket(mockDb, otAhead))
				var aheadCands []*models.Mock
				if refusedOnly {
					aheadCands = filterHTTPExpectContinueRefused(liveAhead, input, headerNoise)
				} else {
					aheadCands = filterOpenAtStop(liveAhead, openOnly)
					if !openOnly {
						aheadCands = filterNotExpectContinueRefused(aheadCands)
					}
				}
				_, plainAhead := splitVariableMocks(aheadCands)
				if len(plainAhead) > 0 {
					aheadIn := *input
					aheadIn.headerValueOnly = strictValueOnlyHeaderSet()
					strictAhead := h.newStrictNoiseFor(ctx, &aheadIn, strictHeaderNoiseFrom(headerNoise), userBodyNoise, urlNoise).withSources(mockDb)
					// Ahead recordings must match with exact login-header values
					// too so a background call with a different token never steals
					// ahead before otPool or poisons HeaderPreferencePairs.
					exactLoginAhead := make([]*models.Mock, 0, len(plainAhead))
					for _, m := range plainAhead {
						if len(loginHeaderDiffsFor(&aheadIn, m, strictAhead)) == 0 {
							exactLoginAhead = append(exactLoginAhead, m)
						}
					}
					if len(exactLoginAhead) > 0 {
						aheadCtx := withExactMatching(
							withOutsideTest(
								context.WithValue(
									context.WithValue(ctx, storeKey{}, mockDb),
									ownedKey{}, openTestOwner(mockDb, nil),
								),
								false,
							),
							true,
						)
						servedAhead, _, retryAhead, errAhead := h.strictServe(aheadCtx, &aheadIn, exactLoginAhead, exactLoginAhead, mockDb, strictAhead, statefulMocks)
						if errors.Is(errAhead, errClaimPreempted) {
							return false, nil, nil, nil
						}
						if errAhead != nil {
							return false, nil, nil, errAhead
						}
						if retryAhead {
							continue
						}
						if servedAhead != nil {
							return true, servedAhead, nil, nil
						}
					}
				}
			}
		}

		// With the switch off a call that is a recording's very request is
		// answered from the recordings of that request alone (keyedExactBody),
		// as the exact-body pass below would answer it; any other reads the
		// whole pool. Never bypass OutsideTestPool or noteOutsideTestServe.
		if !openOnly && !refusedOnly && !fallbackOnly && !exactGiant && !provenswitch.On() {
			if !outsideTest && !hasOTPool {
				kh, err := h.keyedExactBody(ctx, input, mockDb, headerNoise, urlNoise, statefulMocks, endTurn == nil)
				if kh.end != nil {
					endTurn = kh.end
				}
				ctx = kh.ctx
				if err != nil {
					return false, nil, nil, err
				}
				if kh.holdRearm {
					return false, nil, nil, nil
				}
				if kh.found {
					if kh.served == nil {
						continue
					}
					return true, kh.served, nil, nil
				}
			} else if outsideTest && len(otAhead) == 0 && isReadOnlyHTTPInput(input) && !isNarrowOutsideHTTPWrite(input) && !isOutsideLoginBodyRoute(input) &&
				!httpCompareBypassFastPaths.Load() && !h.verifying() && !isDryMatch(ctx) &&
				!envActive && len(urlNoise) == 0 && !exactMatchingForCtx(ctx, mockDb) && !integrations.ExactServing(mockDb) {
				kh, err := h.keyedExactBodyOutsideFast(ctx, input, mockDb, base, headerNoise, statefulMocks)
				if kh.end != nil {
					endTurn = kh.end
				}
				ctx = kh.ctx
				if err != nil {
					return false, nil, nil, err
				}
				if kh.holdRearm {
					return false, nil, nil, nil
				}
				if kh.found {
					if kh.served == nil {
						continue
					}
					h.noteOutsideTestServe(ctx, input, mockDb, kh.served, headerNoise, userBodyNoise, urlNoise, false)
					return true, kh.served, nil, nil
				}
			}
		}

		// With KEPLOY_PROVEN unset on a set carrying background rules
		// (S12Background), keep main's exact unfilteredMocks pool intact for
		// test-own and reusable session calls (never stripping reusable
		// unfiltered mocks), and run exact-only strictServe over
		// integrations.Background only as a fallback after the primary pass
		// misses (for per-test @startup / worker: recordings not in the open
		// test's narrowed view).
		tryExactBackground := func(bctx context.Context, ownDiag *matchDiag, primaryPool []*models.Mock) (matched bool, served *models.Mock, diag *matchDiag, retry bool, err error) {
			if ownDiag != nil && (ownDiag.outsidePauseRefused || ownDiag.shapeBucketRefused) {
				return false, nil, ownDiag, false, nil
			}
			var bgAll []*models.Mock
			var bgMocks []*models.Mock
			if !integrations.ExactServing(mockDb) && !integrations.MockReplaySession(mockDb) && integrations.S12Background(mockDb) {
				bgAll = integrations.Background(mockDb, models.HTTP)
				if refusedOnly {
					bgMocks = filterHTTPExpectContinueRefused(bgAll, input, headerNoise)
				} else {
					bgMocks = filterOpenAtStop(bgAll, openOnly)
					if !openOnly {
						bgMocks = filterNotExpectContinueRefused(bgMocks)
					}
				}
			}
			if len(bgMocks) == 0 {
				return false, nil, ownDiag, false, nil
			}
			// strictServe assumes variableStage has already stripped
			// Spec.Variables mocks; filter them out here so a variable-bearing
			// background recording is never served without binding/rendering.
			plainBg := make([]*models.Mock, 0, len(bgMocks))
			for _, m := range bgMocks {
				if !hasVariables(m) {
					plainBg = append(plainBg, m)
				}
			}
			bgMocks = plainBg
			if len(bgMocks) == 0 {
				return false, nil, ownDiag, false, nil
			}
			if h.ownCall(bctx, input, mockDb, base, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseStrict) {
				return false, nil, ownDiag, false, nil
			}
			var compared []*models.Mock
			if ownDiag != nil {
				compared = ownDiag.pool
			}
			bgStrict := h.newStrictNoiseFor(bctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			bgStrict.noiseStrict = schemaNoiseStrict
			if schemaNoiseDetection && !schemaNoiseStrict {
				if noiseEngine == nil {
					noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
				}
				bgStrict.noiseEngine = noiseEngine
				bgStrict.userBodyNoiseRaw = userBodyNoise
			}
			bgCtx := bctx
			if refusedOnly {
				orderPool := bgAll
				if len(primaryPool) > 0 {
					orderPool = make([]*models.Mock, 0, len(primaryPool)+len(bgAll))
					orderPool = append(orderPool, primaryPool...)
					orderPool = append(orderPool, bgAll...)
				}
				bgCtx = h.withRefusedExpectOrderHook(bctx, mockDb, input, orderPool, ownedBy(bctx), headerNoise, urlNoise, bgStrict, true)
			}
			served, bgDiag, retry, err := h.strictServe(bgCtx, input, bgMocks, compared, mockDb, bgStrict, statefulMocks)
			if errors.Is(err, errClaimPreempted) {
				return false, nil, ownDiag, false, nil
			}
			if err != nil {
				return false, nil, nil, false, err
			}
			if retry {
				return false, nil, nil, true, nil
			}
			if served != nil {
				if how != nil {
					how.strictBg = true
				}
				return true, served, nil, false, nil
			}
			if ownDiag != nil && ownDiag.phase != models.MatchPhaseNoMocks {
				return false, nil, ownDiag, false, nil
			}
			return false, nil, bgDiag, false, nil
		}

		// With the switch off any other call is compared with the
		// recordings of its own method and path (keyedLaxRead), as the
		// passes below compare the whole pool. When env rewrites are active
		// and the keyed path misses, fall through to the full pool so mocks
		// whose path/URL changed under an env rewrite can still match without
		// disabling the keyed fast path for unaffected calls.
		if !openOnly && !refusedOnly && !giantHTTP && !hasOTPool && !outsideTest && !provenswitch.On() {
			if rd, own, ok := h.keyedLaxReadCtx(ctx, input, mockDb, headerNoise, urlNoise); ok {
				if rd.holdRearm {
					return false, nil, nil, nil
				}
				kctx := context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)
				rd.absentFallbackOnly = fallbackOnly
				if noiseEngine == nil {
					noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
				}
				kBucketRepeatableRead := false
				if !httpCompareBypassFastPaths.Load() && len(rd.pass1) >= httpShapeBucketRAMMinMocks {
					bOut, bNarrowed, preRes := h.tryHTTPShapeBucketLookup(
						kctx, input, mockDb, rd.pass1, rd.pass1, exactWinKey, coarseWinKey,
						false, false, false, openOnly, refusedOnly, fallbackOnly, autoURLDynamic,
						schemaNoiseStrict, mockCorrelation, headerNoise, userBodyNoise, urlNoise,
					)
					if preRes != "" {
						if bucketPreRes != "" && bucketPreRes != preRes {
							failedBucketPreRes = append(failedBucketPreRes, bucketPreRes)
						}
						bucketPreRes = preRes
					}
					if bOut == httpBucketRefuse {
						if !openOnly && !refusedOnly && !fallbackOnly && isHTTPLockRenewalCall(input) {
							if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(kctx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
								return true, wrapped, nil, nil
							}
						}
						return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true, shapeBucketRefused: true}, nil
					}
					if (bOut == httpBucketNarrowed || bOut == httpBucketNarrowedRepeatableRead) && len(bNarrowed) > 0 {
						narrowedCopy := bNarrowed
						rd.pass1 = narrowedCopy
						rd.pass2 = func() ([]*models.Mock, error) { return narrowedCopy, nil }
						kctx = context.WithValue(kctx, bucketNarrowedKey{}, true)
						if bOut == httpBucketNarrowedRepeatableRead {
							kBucketRepeatableRead = true
							kctx = context.WithValue(kctx, bucketRepeatableReadKey{}, true)
						}
					}
				}
				matched, served, diag, retry, err := h.laxPasses(kctx, how, input, mockDb, rd, own, &endTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseStrict, statefulMocks && !kBucketRepeatableRead, mockCorrelation)
				if err != nil {
					return false, nil, nil, err
				}
				if retry {
					continue
				}
				if matched {
					return true, served, nil, nil
				}
				if !envActive {
					if fallbackOnly {
						return false, nil, diag, nil
					}
					okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(kctx, diag, nil)
					if retryBg {
						continue
					}
					if !okBg && errBg == nil && !openOnly && !refusedOnly && !fallbackOnly && (diagBg == nil || diagBg.answered == nil) {
						if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(kctx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
							return true, wrapped, nil, nil
						}
					}
					return okBg, servedBg, diagBg, errBg
				}
			}
		}

		// The variables' scope this attempt checks against is read before
		// the pool: a test that begins after this read (its pool swapped in,
		// then its scope begun) makes this attempt's binds stale, so a call
		// checked against the previous test's mocks never binds in the next
		// test (variables.Table.BindAll).
		var scope varScope
		if (exactMatch || provenswitch.On()) && !fallbackOnly {
			scope = readVarScope(mockDb)
		}
		if exactMatch && !fallbackOnly {
			// Under the switch with no exact view a call is compared with
			// the recordings that may be it (keyedStrictRead), as the
			// passes below compare the whole pool; one they do not answer
			// reads it.
			if !openOnly && !refusedOnly && !giantHTTP {
				nextCtx, served, retry, err := h.keyedStrictReadAdmit(ctx, input, mockDb, base, scope, strict, headerNoise, userBodyNoise, urlNoise, statefulMocks, reread, &endTurn)
				ctx = nextCtx
				if err != nil {
					return false, nil, nil, err
				}
				if retry {
					reread = true
					continue
				}
				if served != nil {
					if sk, okSK := shrinkingStrictKeyFor(base, strict); okSK {
						if skE := h.shrinkingStrict.lookup(sk); skE != nil && input.url != nil {
							pk, _ := skE.dynIx.exactPathBucket(input.method, input.url.Path, strict)
							skE.markConsumedForMethod(pk, served, nil, input.method, mockSpentOf(mockDb))
						}
					}
					return true, served, nil, nil
				}
				if !envActive && !outsideTest && !hasOTPool && !h.verifying() && !isDryMatch(ctx) && !reread {
					fastServed, fastRetry, fastErr := h.tryShrinkingStrictFast(ctx, input, mockDb, base, strict, statefulMocks)
					if errors.Is(fastErr, errClaimPreempted) {
						return false, nil, nil, nil
					}
					if fastErr != nil {
						return false, nil, nil, fastErr
					}
					if fastRetry {
						reread = true
						continue
					}
					if fastServed != nil {
						return true, fastServed, nil, nil
					}
				}
			}
		}

		// Fast indexed outside-of-test pool path: when the store provides a
		// keepable OutsidePoolRevision(models.HTTP), match from the revision-
		// cached path/id index (ordered by recordedBefore, never dropped on
		// keeping-door consumes) in O(bucket) instead of scanning the whole
		// pool on every start-up or gap call.
		if hasOTPool && otSnap != nil && otSnap.indexed && !exactGiant && !coarseGiant && !openOnly && !refusedOnly && !fallbackOnly && !envActive && len(urlNoise) == 0 && len(otSnap.unparsed) == 0 && (!hasURLRedaction() || len(otSnap.byRedacted) == 0) && input.url != nil {
			if otSnap.hasOpenAtStop && shouldHoldOpenAtStopRearmFor(input, filterOutsideBucket(mockDb, otSnap.allRaw), headerNoise, exactMatch) {
				return false, nil, nil, nil
			}
			own := openTestOwner(mockDb, nil)
			matchCtx := context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)
			method, path := input.method, input.url.Path
			rawPathBucket := otSnap.pathBucket(method, path)
			// Fast O(1) exact-walk early-stop on large resident outside-of-test
			// buckets (>16) using integrations.WalkExactKey + ExactKeyCursor so
			// identical-route bursts (same6000) skip spent/used prefixes in O(1)
			// without copying or sorting the whole bucket on every call.
			if len(rawPathBucket) > 16 && !otSnap.hasOpenAtStop && !otSnap.hasMultiBootEpoch &&
				!httpCompareBypassFastPaths.Load() &&
				(isReadOnlyHTTPInput(input) || len(rawPathBucket) < httpShapeBucketRAMMinMocks) &&
				len(userBodyNoise) == 0 &&
				!schemaNoiseStrict && !h.verifying() && !isDryMatch(ctx) {
				if fastMatched, fastServed, fastRetry, fastErr := h.tryFastExactOutsideBucket(
					matchCtx, how, input, mockDb, otSnap, rawPathBucket, method, path, headerNoise, statefulMocks,
				); fastErr != nil {
					if errors.Is(fastErr, errClaimPreempted) {
						return false, nil, nil, nil
					}
					return false, nil, nil, fastErr
				} else if fastRetry {
					continue
				} else if fastMatched {
					return true, fastServed, nil, nil
				}
			}
			bucketPool := rawPathBucket
			if len(bucketPool) == 0 && autoURLDynamic {
				bucketPool = otSnap.idBucket(method, path)
			}
			otBucketRepeatableRead := false
			if !httpCompareBypassFastPaths.Load() && len(bucketPool) >= httpShapeBucketRAMMinMocks {
				bOut, bNarrowed, preRes := h.tryHTTPShapeBucketLookup(
					matchCtx, input, mockDb, bucketPool, nil, exactWinKey, coarseWinKey,
					false, false, true, openOnly, refusedOnly, fallbackOnly, autoURLDynamic,
					schemaNoiseStrict, mockCorrelation, headerNoise, userBodyNoise, urlNoise,
				)
				if preRes != "" {
					if bucketPreRes != "" && bucketPreRes != preRes {
						failedBucketPreRes = append(failedBucketPreRes, bucketPreRes)
					}
					bucketPreRes = preRes
				}
				if bOut == httpBucketRefuse {
					if !openOnly && !refusedOnly && !fallbackOnly && isHTTPLockRenewalCall(input) {
						if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
							return true, wrapped, nil, nil
						}
					}
					return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true, shapeBucketRefused: true}, nil
				}
				if (bOut == httpBucketNarrowed || bOut == httpBucketNarrowedRepeatableRead) && len(bNarrowed) > 0 {
					rawPathBucket = bNarrowed
					matchCtx = context.WithValue(matchCtx, bucketNarrowedKey{}, true)
					if bOut == httpBucketNarrowedRepeatableRead {
						otBucketRepeatableRead = true
						matchCtx = context.WithValue(matchCtx, bucketRepeatableReadKey{}, true)
					}
				}
			}
			var p1 []*models.Mock
			if otBucketRepeatableRead {
				p1 = rawPathBucket
			} else {
				p1 = otSnap.orderOutsideBucket(mockDb, rawPathBucket)
			}
			var p2Cached []*models.Mock
			var p2Loaded bool
			loadP2 := func() []*models.Mock {
				if isBucketNarrowed(matchCtx) {
					return p1
				}
				if !p2Loaded {
					p2Cached = otSnap.orderOutsideBucket(mockDb, otSnap.idBucket(method, path))
					p2Loaded = true
				}
				return p2Cached
			}
			liveDest := liveDestination(matchCtx, input)
			if liveDest.host != "" || liveDest.key != "" {
				sameP1, otherP1 := partitionByDest(p1, liveDest)
				needSamePass := len(sameP1) > 0 && len(otherP1) > 0
				if !needSamePass && len(sameP1) == 0 && autoURLDynamic {
					p2Raw := otSnap.idBucket(method, path)
					if len(p2Raw) <= 1 || !outsideReadCannotMatchDifferentPath(matchCtx, mockDb, input, urlNoise) || distinctRecordedPathsAtMostOne(p2Raw) {
						sameP2, _ := partitionByDest(loadP2(), liveDest)
						needSamePass = len(sameP2) > 0
					}
				}
				if needSamePass {
					sameRd := laxRead{
						pass1:       sameP1,
						outsidePool: otSnap,
						pass2: func() ([]*models.Mock, error) {
							sameP2, _ := partitionByDest(loadP2(), liveDest)
							return sameP2, nil
						},
					}
					if noiseEngine == nil {
						noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
					}
					shMatched, shServed, _, shRetry, shErr := h.laxPasses(matchCtx, how, input, mockDb, sameRd, own, &endTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseStrict, statefulMocks && !otBucketRepeatableRead, mockCorrelation)
					if errors.Is(shErr, errClaimPreempted) {
						return false, nil, nil, nil
					}
					if shErr != nil {
						return false, nil, nil, shErr
					}
					if shRetry {
						continue
					}
					if shMatched {
						if shServed != nil {
							nonConsuming := how != nil && how.nonConsumingRuleA
							if !nonConsuming {
								otSnap.noteKeepingServe(mockDb, shServed)
							}
							h.noteOutsideTestServe(matchCtx, input, mockDb, shServed, headerNoise, userBodyNoise, urlNoise, nonConsuming)
						}
						return true, shServed, nil, nil
					}
				}
			}
			otRd := laxRead{
				pass1:       p1,
				outsidePool: otSnap,
				pass2: func() ([]*models.Mock, error) {
					return loadP2(), nil
				},
				missed: func(d *matchDiag) (*matchDiag, error) {
					live := otSnap.orderOutsideBucket(mockDb, otSnap.primary())
					if len(live) == 0 {
						return &matchDiag{phase: models.MatchPhaseNoMocks}, nil
					}
					d.candidates, d.pool = len(live), live
					return d, nil
				},
			}
			if noiseEngine == nil {
				noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
			}
			otMatched, otServed, otDiag, otRetry, otErr := h.laxPasses(matchCtx, how, input, mockDb, otRd, own, &endTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseStrict, statefulMocks && !otBucketRepeatableRead, mockCorrelation)
			if errors.Is(otErr, errClaimPreempted) {
				return false, nil, nil, nil
			}
			if otErr != nil {
				return false, nil, nil, otErr
			}
			if otRetry {
				continue
			}
			if otMatched {
				if otServed != nil {
					nonConsuming := how != nil && how.nonConsumingRuleA
					if !nonConsuming {
						otSnap.noteKeepingServe(mockDb, otServed)
					}
					h.noteOutsideTestServe(matchCtx, input, mockDb, otServed, headerNoise, userBodyNoise, urlNoise, nonConsuming)
				}
				return true, otServed, nil, nil
			}
			if len(otSnap.piiMasked) > 0 {
				piiStrict := h.newStrictNoiseFor(matchCtx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
				piiStrict.noiseStrict = schemaNoiseStrict
				piiPool := otSnap.orderOutsideBucket(mockDb, otSnap.piiMasked)
				if mpFits, mpOK, mpErr := strictMaskedPathUniqueFits(matchCtx, input, liveDest, piiPool, own, mockDb, piiStrict); mpErr != nil {
					return false, nil, nil, mpErr
				} else if mpOK {
					mpServed, _, mpRetry, mpServeErr := h.strictServeMaskedPathFits(matchCtx, input, liveDest, mpFits, own, mockDb, piiStrict, statefulMocks)
					if errors.Is(mpServeErr, errClaimPreempted) {
						return false, nil, nil, nil
					}
					if mpServeErr != nil {
						return false, nil, nil, mpServeErr
					}
					if mpRetry {
						continue
					}
					if mpServed != nil {
						otSnap.noteKeepingServe(mockDb, mpServed)
						h.noteOutsideTestServe(matchCtx, input, mockDb, mpServed, headerNoise, userBodyNoise, urlNoise, false)
						return true, mpServed, nil, nil
					}
				}
			}
			if !otMatched && !isDryMatch(matchCtx) {
				hadMarkedPause := false
				for _, pm := range p1 {
					if pm != nil && len(pm.Spec.ReqBodyNoise) > 0 {
						hadMarkedPause = true
						break
					}
				}
				if hadMarkedPause {
					litStrict := h.newStrictNoiseFor(matchCtx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
					litStrict.noiseStrict = schemaNoiseStrict
					if r139Served, _, r139Err := h.tryServeExactLiteralFromSet(matchCtx, input, liveDest, mockDb, litStrict, own, true, false); r139Err != nil {
						return false, nil, nil, r139Err
					} else if r139Served != nil {
						h.noteOutsideTestServe(matchCtx, input, mockDb, r139Served, headerNoise, userBodyNoise, urlNoise, true)
						return true, r139Served, nil, nil
					}
				}
			}
			if !exactGiant {
				okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(matchCtx, otDiag, nil)
				if retryBg {
					continue
				}
				if !okBg && errBg == nil && !openOnly && !refusedOnly && !fallbackOnly && (diagBg == nil || diagBg.answered == nil) {
					if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
						return true, wrapped, nil, nil
					}
				}
				return okBg, servedBg, diagBg, errBg
			}
		}

		// Fast pre-pool-copy giant outside-of-test path: when exactGiant is
		// true AND otSnap already indexed the resident outside-of-test pool
		// (e.g. legacy no-lifetime sets where 6,003 filler writes sit in
		// otPool alongside a deferred 6,003-mock read cohort), serve directly
		// from the O(1) giant exact bucket + otSnap.pathBucket(method, path)
		// BEFORE copying/filtering all N mocks of otPool into combined.
		if hasOTPool && otSnap != nil && otSnap.indexed && exactGiant && !openOnly && !refusedOnly && !fallbackOnly && !envActive &&
			len(urlNoise) == 0 && len(userBodyNoise) == 0 && !schemaNoiseStrict && !exactMatch &&
			!httpCompareBypassFastPaths.Load() && !h.verifying() && !isDryMatch(ctx) &&
			!otSnap.hasOpenAtStop && !otSnap.hasMultiBootEpoch && len(otSnap.unparsed) == 0 &&
			(!hasURLRedaction() || len(otSnap.byRedacted) == 0) && input.url != nil {
			own := openTestOwner(mockDb, nil)
			matchCtx := context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)
			liveDest := liveDestination(matchCtx, input)
			hostScoped := liveDest.host != "" || liveDest.key != ""
			residentBucket := otSnap.pathBucket(input.method, input.url.Path)
			filterFastChunk := func(raw []*models.Mock, sameHostOnly bool, sawOtherHost *bool) []*models.Mock {
				ch := filterHTTPPrimary(integrations.WithoutSpent(mockDb, raw))
				if len(ch) > 0 && !isReadOnlyHTTPInput(input) {
					if wc := httpBucketWriteClaimsFor(mockDb); wc != nil {
						var filtered []*models.Mock
						for i, m := range ch {
							if m != nil && m.Name != "" && wc.isReserved(m.Name) {
								if filtered == nil {
									filtered = make([]*models.Mock, 0, len(ch)-1)
									filtered = append(filtered, ch[:i]...)
								}
								continue
							}
							if filtered != nil {
								filtered = append(filtered, m)
							}
						}
						if filtered != nil {
							ch = filtered
						}
					}
				}
				if !sameHostOnly || len(ch) == 0 {
					return ch
				}
				same := make([]*models.Mock, 0, len(ch))
				for _, m := range ch {
					if sameDestination(liveDest, recordedDestination(m)) {
						same = append(same, m)
					} else if sawOtherHost != nil {
						*sawOtherHost = true
					}
				}
				return same
			}
			if fMatched, fServed, fRetry, fErr := h.tryGiantExactOutsideFastWithBucket(
				matchCtx, how, input, mockDb, nil, exactWinKey, hostScoped, liveDest, nil, own, headerNoise, nil, statefulMocks, filterFastChunk, residentBucket, true,
			); fErr != nil {
				if errors.Is(fErr, errClaimPreempted) {
					return false, nil, nil, nil
				}
				return false, nil, nil, fErr
			} else if fRetry {
				continue
			} else if fMatched {
				if fServed != nil {
					nonConsuming := how != nil && how.nonConsumingRuleA
					if !nonConsuming {
						otSnap.noteKeepingServe(mockDb, fServed)
					}
					h.noteOutsideTestServe(matchCtx, input, mockDb, fServed, headerNoise, userBodyNoise, urlNoise, nonConsuming)
				}
				return true, fServed, nil, nil
			}
		}

		// Fetch HTTP mocks from BOTH pools:
		//   - Per-test mocks (Lifetime=PerTest): test-specific app
		//     HTTP calls, window-filtered at ingest, consumed on
		//     match. These are the MORE SPECIFIC match for the
		//     current request — they were recorded for exactly this
		//     test's behaviour.
		//   - Session mocks (Lifetime=Session): auth/SigV4/SQS
		//     handshake, reusable across every test, not window-
		//     filtered, not consumed.
		//
		// Ordering: per-test FIRST. If a per-test mock matches, it
		// wins over any session mock that "sort of" matches at the
		// same score — a session mock should only be chosen when no
		// per-test mock matches at all. This prevents the subtle
		// regression where a per-test mock for the current test gets
		// passed over in favour of a session mock that tied on
		// schema but wasn't recorded for this test.
		//
		// Pre-unification this parser only consumed session mocks
		// (via GetUnFilteredMocks returning the full unfiltered pool
		// that included untagged HTTP as session-by-kind). Post-
		// Phase-3 tag-only routing, per-test HTTP mocks land in the
		// per-test pool — they need to be reachable here.
		var (
			perTestMocks            []*models.Mock
			sessionMocks            []*models.Mock
			own                     func(*models.Mock) bool
			preBucketNarrowed       bool
			preBucketRepeatableRead bool
		)
		if hasOTPool {
			own = openTestOwner(mockDb, nil)
			ctx = context.WithValue(ctx, ownedKey{}, own)
			ctx = context.WithValue(ctx, storeKey{}, mockDb)
		} else {
			perTestMocks, err = mockDb.GetPerTestMocksInWindow()
			if err != nil {
				utils.LogError(h.Logger, err, "failed to get per-test mocks")
				return false, nil, nil, errors.New("error while matching the request with the mocks")
			}
			own = openTestOwner(mockDb, perTestMocks)
			ctx = context.WithValue(ctx, ownedKey{}, own)
			ctx = context.WithValue(ctx, storeKey{}, mockDb)
		}
		skipBucketForExactBody := false
		maxBootEpochExactBody, maxBootKnownExactBody := integrations.MaxStartupBootEpochOf(mockDb, integrations.StartupCutoffOf(mockDb), models.HTTP, exactWinKey)
		bootSafeExactBody := maxBootKnownExactBody && maxBootEpochExactBody == 0
		if maxBootKnownExactBody && maxBootEpochExactBody > 0 {
			skipBucketForExactBody = true
		}
		if exactGiant && bootSafeExactBody && bodyWinKey != "" && !bodyGiant && len(userBodyNoise) == 0 && input.url != nil {
			checkResidentExactBody := func(list []*models.Mock) bool {
				for _, rm := range list {
					if rm == nil || rm.Kind != models.HTTP || rm.Spec.HTTPReq == nil {
						continue
					}
					if string(rm.Spec.HTTPReq.Method) != input.method {
						continue
					}
					if len(rm.Spec.HTTPReq.Body) == len(input.body) && rm.Spec.HTTPReq.Body == string(input.body) {
						if recPath, _ := recordedStrictURL(rm); recPath == input.url.Path {
							return true
						}
					}
				}
				return false
			}
			if hasOTPool {
				skipBucketForExactBody = checkResidentExactBody(otPool)
			} else {
				cacheDb := unwrapHTTPCacheKeyDb(mockDb)
				if unf, uErr := cacheDb.GetSessionScopedMocks(); uErr == nil && checkResidentExactBody(unf) {
					skipBucketForExactBody = true
				} else if st, sErr := cacheDb.GetStartupMocks(); sErr == nil && checkResidentExactBody(st) {
					skipBucketForExactBody = true
				}
			}
		}
		if !skipBucketForExactBody && !httpCompareBypassFastPaths.Load() && !openOnly && !refusedOnly && !fallbackOnly &&
			(exactGiant || (coarseGiant && coarseWinKey != "") || (isHTTPLockRenewalCall(input) && integrations.WindowKindActive(mockDb, models.HTTP))) {
			var preResident []*models.Mock
			// When the route is not off-heap giant (e.g. ~600 lock
			// renewals inside a 12,000-mock set), pass live resident
			// TreeDb pointers (unfiltered/session-scoped first, then
			// startup) so hydrateOne resolves resident mocks directly
			// with matching tier-local TestModeInfo.ID.
			if !exactGiant && !coarseGiant {
				if hasOTPool {
					preResident = otPool
				} else {
					cacheDb := unwrapHTTPCacheKeyDb(mockDb)
					unf, _ := cacheDb.GetSessionScopedMocks()
					startup, _ := cacheDb.GetStartupMocks()
					if len(unf) > 0 && len(startup) > 0 {
						preResident = append(append(make([]*models.Mock, 0, len(unf)+len(startup)), unf...), startup...)
					} else if len(unf) > 0 {
						preResident = unf
					} else {
						preResident = startup
					}
				}
			}
			outsideForBucket := outsideTest || hasOTPool || h.isHTTPOutsideTestAnyMode(mockDb, mockDb)
			skipBucketForVerifiedNarrow := false
			if exactGiant && outsideForBucket && !exactMatch && len(input.body) > 0 && len(userBodyNoise) == 0 && !envrewrite.Active(ctx) && !httpSetMayHaveRedactedURL(mockDb) {
				if bf, okBF := mockDb.(integrations.BeforeFirstTestChecker); okBF && bf.BeforeFirstTest() {
					if plan := httpBuildNarrowPlan(mockDb, exactWinKey, input.body); plan != nil {
						if nKeys, cands, okAll := loadVerifiedHTTPNarrowCands(ctx, mockDb, perTestMocks, input, plan); okAll {
							skipBucketForVerifiedNarrow = true
							ctx = context.WithValue(ctx, httpPreloadedNarrowKey{}, &httpPreloadedNarrow{
								narrowKeys: nKeys,
								cands:      cands,
							})
						} else {
							ctx = context.WithValue(ctx, httpNarrowAbortedKey{}, true)
						}
					}
				}
			}
			if !skipBucketForVerifiedNarrow {
				bOut, bNarrowed, preRes := h.tryHTTPShapeBucketLookup(
					ctx, input, mockDb, preResident, perTestMocks, exactWinKey, coarseWinKey,
					exactGiant, coarseGiant, outsideForBucket, openOnly, refusedOnly, fallbackOnly, autoURLDynamic,
					schemaNoiseStrict, mockCorrelation, headerNoise, userBodyNoise, urlNoise,
				)
				if bucketPreRes != "" && bucketPreRes != preRes {
					failedBucketPreRes = append(failedBucketPreRes, bucketPreRes)
				}
				bucketPreRes = preRes
				if bOut == httpBucketRefuse {
					if !openOnly && !refusedOnly && !fallbackOnly && isHTTPLockRenewalCall(input) {
						if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(ctx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
							return true, wrapped, nil, nil
						}
					}
					return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true, shapeBucketRefused: true}, nil
				}
				if (bOut == httpBucketNarrowed || bOut == httpBucketNarrowedRepeatableRead) && len(bNarrowed) > 0 {
					exactGiant = false
					coarseGiant = false
					giantHTTP = false
					sessionMocks = bNarrowed
					preBucketNarrowed = true
					ctx = context.WithValue(ctx, bucketNarrowedKey{}, true)
					if bOut == httpBucketNarrowedRepeatableRead {
						preBucketRepeatableRead = true
						ctx = context.WithValue(ctx, bucketRepeatableReadKey{}, true)
					}
				} else if bucketPreRes != "" {
					failedBucketPreRes = append(failedBucketPreRes, bucketPreRes)
					bucketPreRes = ""
				}
			}
		}
		if !preBucketNarrowed {
			if hasOTPool {
				// Use the store-separated outside-of-test pool alone (never ahead)
				// so released laxPasses cannot consume next-test recordings.
				sessionMocks = otPool
			} else {
				//nolint:staticcheck // SA1019: union of startup + session is the intended reusable pool.
				sessionMocks, err = mockDb.GetSessionMocks()
				if err != nil {
					utils.LogError(h.Logger, err, "failed to get session mocks")
					return false, nil, nil, errors.New("error while matching the request with the mocks")
				}
			}
		}
		var combined []*models.Mock
		if preBucketNarrowed && len(sessionMocks) > 0 && len(perTestMocks) > 0 && integrations.OwnedByOpenTest(mockDb, sessionMocks[0]) {
			combined = sessionMocks
		} else {
			combined = make([]*models.Mock, 0, len(perTestMocks)+len(sessionMocks))
			combined = append(combined, perTestMocks...)
			combined = append(combined, sessionMocks...)
		}
		// Less what a test kept for its repeats and is over with (when the
		// shape-bucket index explicitly returned a repeatable outside lookup/read,
		// keep repeatable outside mocks while still dropping spent open-test own
		// mocks so open tests consume their own rows once and fall cleanly onto
		// matching repeatable outside mocks).
		if !preBucketRepeatableRead {
			kept := integrations.WithoutSpent(mockDb, combined)
			if len(kept) < len(combined) {
				keptSet := make(map[*models.Mock]struct{}, len(kept))
				for _, m := range kept {
					keptSet[m] = struct{}{}
				}
				for _, m := range combined {
					if m == nil {
						continue
					}
					if _, ok := keptSet[m]; ok {
						continue
					}
					if !integrations.OwnedByOpenTest(mockDb, m) &&
						integrations.IsOutsideEveryTestRecording(mockDb, m) &&
						(isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, m)) &&
						(len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m)) {
						kept = append(kept, m)
					}
				}
			}
			combined = kept
		} else {
			var filtered []*models.Mock
			for i, m := range combined {
				if m != nil && integrations.OwnedByOpenTest(mockDb, m) && !isReadOnlyOrLookupHTTPMock(m) {
					if len(integrations.WithoutSpent(mockDb, []*models.Mock{m})) == 0 {
						if filtered == nil {
							filtered = make([]*models.Mock, 0, len(combined)-1)
							filtered = append(filtered, combined[:i]...)
						}
						continue
					}
				}
				if filtered != nil {
					filtered = append(filtered, m)
				}
			}
			if filtered != nil {
				combined = filtered
			}
		}
		if !openOnly && !refusedOnly && shouldHoldOpenAtStopRearmFor(input, combined, headerNoise, exactMatch) {
			return false, nil, nil, nil
		}
		var unfilteredMocks []*models.Mock
		var refusedOrderPool []*models.Mock
		matchCtx := ctx
		switch {
		case refusedOnly:
			unfilteredMocks = filterHTTPExpectContinueRefused(combined, input, headerNoise)
			refusedOrderPool = append([]*models.Mock(nil), combined...)
			matchCtx = h.withRefusedExpectOrderHook(ctx, mockDb, input, refusedOrderPool, own, headerNoise, urlNoise, strict, exactMatch)
		case openOnly:
			unfilteredMocks = filterHTTPOpenAtStop(combined)
		default:
			unfilteredMocks = filterHTTPPrimary(combined)
		}

		if debugOn(h.Logger) {
			// Log all mock names in a single line for better readability
			h.Logger.Debug("mocks under consideration for match function", zap.Strings("mock names", mockNamesOf(unfilteredMocks)))

			h.Logger.Debug(fmt.Sprintf("Length of unfilteredMocks:%v", len(unfilteredMocks)))
		}

		hasGiantPool := exactGiant || coarseGiant
		if len(unfilteredMocks) == 0 && !hasGiantPool {
			phase := models.MatchPhaseNoMocks
			if integrations.WindowKindActive(mockDb, models.HTTP) && integrations.WindowTotalByKind(mockDb, models.HTTP) > 0 {
				phase = models.MatchPhaseSchema
			}
			if fallbackOnly {
				return false, nil, &matchDiag{phase: phase}, nil
			}
			okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(ctx, &matchDiag{phase: phase}, refusedOrderPool)
			if retryBg {
				continue
			}
			if !okBg && exactMatch && !integrations.MockReplaySession(mockDb) && !openOnly && !refusedOnly && !isDryMatch(matchCtx) && !strict.noiseStrict {
				if reclaimed := h.strictReclaimWordStolenMock(matchCtx, input, liveDestination(matchCtx, input), own, mockDb, strict); reclaimed != nil {
					return true, reclaimed, nil, nil
				}
			}
			if !okBg && errBg == nil && !openOnly && !refusedOnly && !fallbackOnly && (diagBg == nil || diagBg.answered == nil) {
				if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
					return true, wrapped, nil, nil
				}
			}
			return okBg, servedBg, diagBg, errBg
		}

		// Under the proven switch a mock that declares variable places is
		// served by the variable pass alone (variables.go): no later pass
		// sees it, so it is never served on a call whose variables do not
		// hold. With the switch off nothing here runs.
		comparedPool := unfilteredMocks
		if (exactMatch || provenswitch.On()) && !fallbackOnly {
			vs, err := h.variableStage(matchCtx, input, mockDb, scope, unfilteredMocks, headerNoise, userBodyNoise, urlNoise, statefulMocks)
			if errors.Is(err, errClaimPreempted) {
				return false, nil, nil, nil
			}
			if err != nil {
				return false, nil, nil, err
			}
			if vs.retry {
				continue
			}
			if vs.served != nil {
				return true, vs.served, nil, nil
			}
			if vs.diag != nil {
				return false, nil, vs.diag, nil
			}
			if len(vs.rest) == 0 && !exactGiant && !coarseGiant {
				// Every recording declares variables, and none fits. Still
				// check background recordings (@startup / worker:) before
				// returning the miss so background calls remain reachable.
				varMissDiag := &matchDiag{phase: models.MatchPhaseSchema, candidates: len(comparedPool), pool: comparedPool}
				okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(matchCtx, varMissDiag, refusedOrderPool)
				if retryBg {
					continue
				}
				return okBg, servedBg, diagBg, errBg
			}
			unfilteredMocks = vs.rest
		}

		// Shared staging-scoped ShapeBucketIndex pre-walk gate (RAM and giant
		// off-heap disk): refuses never-recorded calls in O(1) with zero disk
		// loads and narrows recorded-with-today's-date calls to only their
		// matching static bucket before strictServe / matchGiantStrict /
		// matchGiantLax / laxPasses.
		bucketRepeatableRead := preBucketRepeatableRead
		if preBucketNarrowed && len(sessionMocks) > 0 {
			unfilteredMocks = sessionMocks
			comparedPool = sessionMocks
		}
		if !preBucketNarrowed && !skipBucketForExactBody && matchCtx.Value(httpPreloadedNarrowKey{}) == nil && !httpCompareBypassFastPaths.Load() && (exactGiant || (coarseGiant && coarseWinKey != "") || len(unfilteredMocks) >= httpShapeBucketRAMMinMocks) {
			outsideForBucket := outsideTest || h.isHTTPOutsideTestAnyMode(mockDb, mockDb)
			skipBucketForVerifiedNarrow := false
			if matchCtx.Value(httpNarrowAbortedKey{}) == nil && exactGiant && outsideForBucket && !exactMatch && !openOnly && !refusedOnly && !fallbackOnly && len(input.body) > 0 && len(userBodyNoise) == 0 && !envrewrite.Active(matchCtx) && !httpSetMayHaveRedactedURL(mockDb) {
				if bf, okBF := mockDb.(integrations.BeforeFirstTestChecker); okBF && bf.BeforeFirstTest() {
					if plan := httpBuildNarrowPlan(mockDb, exactWinKey, input.body); plan != nil {
						if nKeys, cands, okAll := loadVerifiedHTTPNarrowCands(matchCtx, mockDb, perTestMocks, input, plan); okAll {
							skipBucketForVerifiedNarrow = true
							matchCtx = context.WithValue(matchCtx, httpPreloadedNarrowKey{}, &httpPreloadedNarrow{
								narrowKeys: nKeys,
								cands:      cands,
							})
						} else {
							matchCtx = context.WithValue(matchCtx, httpNarrowAbortedKey{}, true)
						}
					}
				}
			}
			if !skipBucketForVerifiedNarrow {
				bOut, bNarrowed, preRes := h.tryHTTPShapeBucketLookup(
					matchCtx, input, mockDb, unfilteredMocks, perTestMocks, exactWinKey, coarseWinKey,
					exactGiant, coarseGiant, outsideForBucket, openOnly, refusedOnly, fallbackOnly, autoURLDynamic,
					schemaNoiseStrict, mockCorrelation, headerNoise, userBodyNoise, urlNoise,
				)
				if preRes != "" {
					if bucketPreRes != "" && bucketPreRes != preRes {
						failedBucketPreRes = append(failedBucketPreRes, bucketPreRes)
					}
					bucketPreRes = preRes
				}
				if bOut == httpBucketRefuse {
					if !openOnly && !refusedOnly && !fallbackOnly && isHTTPLockRenewalCall(input) {
						if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
							return true, wrapped, nil, nil
						}
					}
					return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true, shapeBucketRefused: true}, nil
				}
				if (bOut == httpBucketNarrowed || bOut == httpBucketNarrowedRepeatableRead) && len(bNarrowed) > 0 {
					exactGiant = false
					coarseGiant = false
					giantHTTP = false
					unfilteredMocks = bNarrowed
					comparedPool = bNarrowed
					matchCtx = context.WithValue(matchCtx, bucketNarrowedKey{}, true)
					if bOut == httpBucketNarrowedRepeatableRead {
						bucketRepeatableRead = true
						matchCtx = context.WithValue(matchCtx, bucketRepeatableReadKey{}, true)
					}
				}
			}
		}

		// Under the proven switch the rest are answered only by a recording
		// of this very call, outside known noise (strict.go,
		// strict_compare.go): no lenient pass, no closest match and no fuzzy
		// fallback below (design v14 row S1).
		if exactMatch && !fallbackOnly {
			if exactGiant {
				if endTurn == nil {
					turn, end, aErr := admit(matchCtx, input.client, int64(len(input.body)))
					if aErr != nil {
						return false, nil, nil, aErr
					}
					endTurn = end
					matchCtx = turn
					if !refusedOnly {
						ctx = turn
					}
				}
				// Fast path when exact (method, path) is giant (>4096) but the
				// exact (method, path, body) cohort is <=4096 (100% resident
				// after EnsureWindowCohort): serve an exact-body literal strict
				// match directly without streaming the giant route cohort from
				// disk. When a URL redaction callback is armed, accept only
				// zero-redacted-slot literal candidates here and fall through
				// to matchGiantStrict otherwise; allowDynamic stays false so
				// body-filtered candidates never bypass dynamic matching on the
				// open test's own recordings.
				if bootSafeExactBody && bodyWinKey != "" && !bodyGiant && len(userBodyNoise) == 0 && len(unfilteredMocks) > 0 && !openOnly && !refusedOnly && !isDryMatch(matchCtx) {
					var (
						exactBodyPool []*models.Mock
						urlRes        []*regexp.Regexp
						urlResBuilt   bool
					)
					redactOn := httpSetMayHaveRedactedURL(mockDb)
					for _, m := range unfilteredMocks {
						if m == nil || m.Spec.HTTPReq == nil || len(m.Spec.HTTPReq.Body) != len(input.body) || m.Spec.HTTPReq.Body != string(input.body) {
							continue
						}
						if redactOn && len(m.Noise) > 0 {
							if !urlResBuilt {
								urlRes, urlResBuilt = compileURLNoise(h.Logger, urlNoise), true
							}
							if httpURLRedactedSlots(input, m, urlRes) > 0 {
								continue
							}
						}
						exactBodyPool = append(exactBodyPool, m)
					}
					if len(exactBodyPool) > 0 {
						bServed, bDiag, bRetry, bErr := h.strictServeKnown(matchCtx, input, exactBodyPool, comparedPool, mockDb, strict, statefulMocks, false, false, false)
						if errors.Is(bErr, errClaimPreempted) {
							return false, nil, nil, nil
						}
						if bErr != nil {
							return false, nil, nil, bErr
						}
						if bRetry {
							continue
						}
						if bServed != nil {
							return true, bServed, nil, nil
						}
						if bDiag != nil && bDiag.answered != nil {
							return false, nil, bDiag, nil
						}
					}
				}
				matched, served, diag, retry, err := h.matchGiantStrict(matchCtx, input, mockDb, perTestMocks, unfilteredMocks, comparedPool, exactWinKey, openOnly, strict, statefulMocks, own)
				if errors.Is(err, errClaimPreempted) {
					return false, nil, nil, nil
				}
				if err != nil {
					return false, nil, nil, err
				}
				if retry {
					continue
				}
				if matched {
					return true, served, nil, nil
				}
				if diag != nil && diag.answered != nil {
					return false, nil, diag, nil
				}
				// Giant cohort (> 4,096 recordings on the route) found no exact
				// fit: when the open test has resident mocks, run strictServeKnown
				// on those resident mocks so dynamic matching and --mock-noise-detection
				// learning still operate instead of silently refusing.
				if !openOnly && !refusedOnly && !isDryMatch(matchCtx) {
					var giantOpenPool []*models.Mock
					if len(unfilteredMocks) > 0 && own != nil {
						for _, m := range unfilteredMocks {
							if own(m) {
								giantOpenPool = append(giantOpenPool, m)
							}
						}
					}
					if len(giantOpenPool) > 0 {
						gServed, gDiag, gRetry, gErr := h.strictServeKnown(matchCtx, input, giantOpenPool, comparedPool, mockDb, strict, statefulMocks, false, false, !fallbackOnly && !isDryMatch(matchCtx))
						if errors.Is(gErr, errClaimPreempted) {
							return false, nil, nil, nil
						}
						if gErr != nil {
							return false, nil, nil, gErr
						}
						if gRetry {
							continue
						}
						if gServed != nil {
							return true, gServed, nil, nil
						}
						if gDiag != nil && gDiag.answered != nil {
							return false, nil, gDiag, nil
						}
					}
					if strict.noiseEngine != nil && strict.noiseEngine.DetectionEnabled() && !strict.noiseEngine.StrictEnabled() {
						h.emitGiantCohortLearnNoticeOnce(mockDb, input)
					}
				}
				okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(matchCtx, diag, refusedOrderPool)
				if retryBg {
					continue
				}
				if !okBg && diagBg != nil {
					// Failure Mode B (exactGiant, exact cohort > 4096) stays
					// fail-closed and never runs Pass-1 absent-header fallback.
					diagBg.strictSchemaCandidate = true
				}
				if !okBg && errBg == nil && !openOnly && !refusedOnly && !fallbackOnly && (diagBg == nil || diagBg.answered == nil) {
					if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
						return true, wrapped, nil, nil
					}
				}
				return okBg, servedBg, diagBg, errBg
			}
			if endTurn == nil {
				if weight := int64(len(input.body)) + recordedBytes(unfilteredMocks, models.Method(input.method)); weight > heavyCallBytes {
					turn, end, aErr := admit(matchCtx, input.client, weight)
					if aErr != nil {
						return false, nil, nil, aErr
					}
					endTurn = end
					matchCtx = turn
					if !refusedOnly {
						ctx = turn
					}
				}
			}
			knownNoFits := false
			knownNoConsumed := false
			if indexedNoFitsGen != 0 && !envActive && !integrations.CallViewMoved(mockDb) {
				if curGen, ok := integrations.StagingGenerationOf(mockDb, models.HTTP); ok && curGen == indexedNoFitsGen {
					knownNoFits = true
					knownNoConsumed = indexedNoConsumedGen == curGen
				}
			}
			var skEntry *shrinkingStrictEntry
			if exactMatch && !fallbackOnly && !openOnly && !refusedOnly && !exactGiant && !outsideTest && !hasOTPool && !envActive && !h.verifying() && !isDryMatch(matchCtx) &&
				!integrations.ExactServing(mockDb) && !integrations.S12Background(mockDb) && len(comparedPool) == len(unfilteredMocks) && len(unfilteredMocks) > 64 {
				if consumed, oneView := integrations.ConsumedInCallView(mockDb); !oneView || len(consumed) == 0 {
					if sk, okSK := shrinkingStrictKeyFor(base, strict); okSK {
						skEntry = h.shrinkingStrict.lookup(sk)
						if skEntry == nil {
							hasOAS := false
							for _, cm := range combined {
								if isOpenAtStop(cm) {
									hasOAS = true
									break
								}
							}
							if !hasOAS {
								skEntry = h.shrinkingStrict.store(base, sk, unfilteredMocks, perTestMocks, strict)
							}
						}
					}
				}
			}
			served, diag, retry, err := h.strictServeKnown(matchCtx, input, unfilteredMocks, comparedPool, mockDb, strict, statefulMocks && !bucketRepeatableRead, knownNoFits, knownNoConsumed, !fallbackOnly && !isDryMatch(matchCtx))
			if served != nil && skEntry != nil && input.url != nil {
				pk := ""
				if served.Spec.HTTPReq != nil {
					rp, _ := recordedStrictURL(served)
					pk, _ = skEntry.dynIx.exactPathBucket(string(served.Spec.HTTPReq.Method), rp, strict)
				}
				skEntry.markConsumedForMethod(pk, served, own, input.method, mockSpentOf(mockDb))
			}
			if errors.Is(err, errClaimPreempted) {
				return false, nil, nil, nil
			}
			if err != nil {
				return false, nil, nil, err
			}
			if retry {
				if bucketPreRes != "" {
					httpBucketWriteClaimsFor(mockDb).unreserve(bucketPreRes)
					bucketPreRes = ""
				}
				if isBucketNarrowed(matchCtx) && len(unfilteredMocks) == 1 && unfilteredMocks[0] != nil && unfilteredMocks[0].Name != "" {
					nm := unfilteredMocks[0].Name
					if failedSingleBucketClaims == nil {
						failedSingleBucketClaims = make(map[string]struct{}, 2)
					}
					if _, seen := failedSingleBucketClaims[nm]; seen {
						return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true, shapeBucketRefused: true}, nil
					}
					failedSingleBucketClaims[nm] = struct{}{}
				}
				continue
			}
			if served == nil {
				if isBucketNarrowed(matchCtx) {
					if len(unfilteredMocks) == 0 && preBucketNarrowed && !preBucketRepeatableRead && attempts < maxMatchCascadeAttempts {
						if bucketPreRes != "" {
							httpBucketWriteClaimsFor(mockDb).unreserve(bucketPreRes)
							bucketPreRes = ""
						}
						continue
					}
					if diag == nil {
						diag = &matchDiag{phase: models.MatchPhaseStrict}
					}
					diag.outsidePauseRefused = true
					diag.shapeBucketRefused = true
					return false, nil, diag, nil
				}
				if diag != nil && diag.answered != nil {
					return false, nil, diag, nil
				}
				okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(matchCtx, diag, refusedOrderPool)
				if retryBg {
					continue
				}
				if !okBg && !provenswitch.On() && integrations.TolerateAbsentHeaderKeysFor(mockDb) && diagBg != nil && (diagBg.phase == models.MatchPhaseStrict || (envActive && diagBg.phase == models.MatchPhaseSchema)) {
					if strictSchema, sErr := h.SchemaMatch(matchCtx, input, diagBg.pool, headerNoise, urlNoise, false); sErr != nil || len(strictSchema) > 0 {
						diagBg.strictSchemaCandidate = true
					}
				}
				if !okBg && errBg == nil && !openOnly && !refusedOnly && !fallbackOnly && (diagBg == nil || (diagBg.answered == nil && (isHTTPLockRenewalCall(input) || (!diagBg.outsidePauseRefused && !diagBg.shapeBucketRefused)))) {
					if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
						return true, wrapped, nil, nil
					}
				}
				return okBg, servedBg, diagBg, errBg
			}
			return true, served, nil, nil
		}

		// Giant-cohort streaming (!KEPLOY_PROVEN): kept in its own
		// helper method so its streaming closures do not cause matchCascade's
		// stack locals (noiseEngine, endTurn, ctx) to escape on the normal
		// non-giant hot path (decode_cost_test.go).
		if giantHTTP {
			if fallbackOnly {
				if len(unfilteredMocks) == 0 {
					return false, nil, nil, nil
				}
				fbWhole := laxRead{
					pass1:              unfilteredMocks,
					compared:           comparedPool,
					absentFallbackOnly: true,
				}
				if noiseEngine == nil {
					noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
				}
				fbMatched, fbServed, fbDiag, fbRetry, fbErr := h.laxPasses(matchCtx, how, input, mockDb, fbWhole, own, &endTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, false, schemaNoiseStrict, statefulMocks, mockCorrelation)
				if errors.Is(fbErr, errClaimPreempted) {
					return false, nil, nil, nil
				}
				if fbErr != nil {
					return false, nil, nil, fbErr
				}
				if fbRetry {
					continue
				}
				if fbMatched {
					if outsideTest && fbServed != nil {
						nonConsuming := how != nil && how.nonConsumingRuleA
						if !nonConsuming && otSnap != nil {
							otSnap.noteKeepingServe(mockDb, fbServed)
						}
						h.noteOutsideTestServe(matchCtx, input, mockDb, fbServed, headerNoise, userBodyNoise, urlNoise, nonConsuming)
					}
					return true, fbServed, nil, nil
				}
				return false, nil, fbDiag, nil
			}
			nextCtx, newEndTurn, matched, served, diag, retry, tryBg, err := h.matchGiantLax(
				matchCtx, how, input, mockDb, perTestMocks, unfilteredMocks, comparedPool,
				exactWinKey, coarseWinKey, bodyWinKey, exactGiant, coarseGiant, bodyGiant, outsideTest, openOnly, own, endTurn,
				schemaNoiseDetection, schemaNoiseStrict, headerNoise, userBodyNoise, urlNoise,
				autoURLDynamic, statefulMocks, mockCorrelation,
			)
			if newEndTurn != nil {
				endTurn = newEndTurn
			}
			ctx = nextCtx
			if errors.Is(err, errClaimPreempted) {
				return false, nil, nil, nil
			}
			if err != nil {
				return false, nil, nil, err
			}
			if retry {
				if isBucketNarrowed(matchCtx) && len(unfilteredMocks) == 1 && unfilteredMocks[0] != nil && unfilteredMocks[0].Name != "" {
					nm := unfilteredMocks[0].Name
					if failedSingleBucketClaims == nil {
						failedSingleBucketClaims = make(map[string]struct{}, 2)
					}
					if _, seen := failedSingleBucketClaims[nm]; seen {
						return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true, shapeBucketRefused: true}, nil
					}
					failedSingleBucketClaims[nm] = struct{}{}
				}
				continue
			}
			if matched {
				if outsideTest && served != nil {
					if otSnap != nil {
						otSnap.noteKeepingServe(mockDb, served)
					}
					h.noteOutsideTestServe(matchCtx, input, mockDb, served, headerNoise, userBodyNoise, urlNoise, false)
				}
				return true, served, nil, nil
			}
			if !tryBg {
				return false, nil, diag, nil
			}
			okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(ctx, diag, refusedOrderPool)
			if retryBg {
				continue
			}
			if !okBg && errBg == nil && !openOnly && !refusedOnly && !fallbackOnly && (diagBg == nil || (diagBg.answered == nil && (isHTTPLockRenewalCall(input) || (!diagBg.outsidePauseRefused && !diagBg.shapeBucketRefused)))) {
				if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
					return true, wrapped, nil, nil
				}
			}
			return okBg, servedBg, diagBg, errBg
		}

		// Outside a test: same host always comes first (HTTP/1 still falls back
		// to another host when no same-host recording matches, matching the released version).
		if outsideTest && !fallbackOnly {
			liveDest := liveDestination(matchCtx, input)
			if liveDest.host != "" || liveDest.key != "" {
				var sameHost, otherHost []*models.Mock
				for _, m := range unfilteredMocks {
					if sameDestination(liveDest, recordedDestination(m)) {
						sameHost = append(sameHost, m)
					} else {
						otherHost = append(otherHost, m)
					}
				}
				if len(sameHost) > 0 && len(otherHost) > 0 {
					sameWhole := laxRead{
						pass1:              sameHost,
						compared:           sameHost,
						absentFallbackOnly: false,
					}
					if noiseEngine == nil {
						noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
					}
					shMatched, shServed, _, shRetry, shErr := h.laxPasses(matchCtx, how, input, mockDb, sameWhole, own, &endTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseStrict, statefulMocks, mockCorrelation)
					if errors.Is(shErr, errClaimPreempted) {
						return false, nil, nil, nil
					}
					if shErr != nil {
						return false, nil, nil, shErr
					}
					if shRetry {
						continue
					}
					if shMatched {
						if shServed != nil {
							nonConsuming := how != nil && how.nonConsumingRuleA
							h.noteOutsideTestServe(matchCtx, input, mockDb, shServed, headerNoise, userBodyNoise, urlNoise, nonConsuming)
						}
						return true, shServed, nil, nil
					}
				}
			}
		}

		// The passes read the whole pool without allocating closures.
		whole := laxRead{
			pass1:              unfilteredMocks,
			compared:           comparedPool,
			absentFallbackOnly: fallbackOnly,
		}
		if noiseEngine == nil {
			noiseEngine = mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
		}
		matched, served, diag, retry, err := h.laxPasses(matchCtx, how, input, mockDb, whole, own, &endTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, schemaNoiseStrict, statefulMocks && !bucketRepeatableRead, mockCorrelation)
		if errors.Is(err, errClaimPreempted) {
			return false, nil, nil, nil
		}
		if err != nil {
			return false, nil, nil, err
		}
		if retry {
			continue
		}
		if matched {
			if outsideTest && served != nil {
				nonConsuming := how != nil && how.nonConsumingRuleA
				h.noteOutsideTestServe(matchCtx, input, mockDb, served, headerNoise, userBodyNoise, urlNoise, nonConsuming)
			}
			return true, served, nil, nil
		}
		if isBucketNarrowed(matchCtx) {
			if diag == nil {
				diag = &matchDiag{phase: models.MatchPhaseStrict}
			}
			diag.outsidePauseRefused = true
			diag.shapeBucketRefused = true
			return false, nil, diag, nil
		}
		if fallbackOnly {
			return false, nil, diag, nil
		}
		if outsideTest && anyMockMayHaveMaskedURL(unfilteredMocks) {
			piiStrict := h.newStrictNoiseFor(matchCtx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			piiStrict.noiseStrict = schemaNoiseStrict
			live := liveDestination(matchCtx, input)
			if mpFits, mpOK, mpErr := strictMaskedPathUniqueFits(matchCtx, input, live, unfilteredMocks, own, mockDb, piiStrict); mpErr != nil {
				return false, nil, nil, mpErr
			} else if mpOK {
				mpServed, _, mpRetry, mpServeErr := h.strictServeMaskedPathFits(matchCtx, input, live, mpFits, own, mockDb, piiStrict, statefulMocks)
				if errors.Is(mpServeErr, errClaimPreempted) {
					return false, nil, nil, nil
				}
				if mpServeErr != nil {
					return false, nil, nil, mpServeErr
				}
				if mpRetry {
					continue
				}
				if mpServed != nil {
					h.noteOutsideTestServe(matchCtx, input, mockDb, mpServed, headerNoise, userBodyNoise, urlNoise, false)
					return true, mpServed, nil, nil
				}
			}
		}
		okBg, servedBg, diagBg, retryBg, errBg := tryExactBackground(ctx, diag, refusedOrderPool)
		if retryBg {
			continue
		}
		if !okBg && errBg == nil && !openOnly && !refusedOnly && !fallbackOnly && (diagBg == nil || (diagBg.answered == nil && (isHTTPLockRenewalCall(input) || (!diagBg.outsidePauseRefused && !diagBg.shapeBucketRefused)))) {
			if wrapped, okWrap := h.tryHTTPOutsideLockRenewalWrap(matchCtx, input, mockDb, exactMatch, strict, headerNoise, userBodyNoise, urlNoise); okWrap {
				return true, wrapped, nil, nil
			}
		}
		return okBg, servedBg, diagBg, errBg
	}
}

// httpGiantStreamChunkSize returns the off-heap streaming chunk size for giant
// HTTP cohorts. Single-boot cohorts use 32-mock chunks so an early hit avoids
// loading thousands of mocks; multi-boot startup cohorts (where boot-0
// recordings precede higher-epoch winners) use maxHTTPGiantStreamChunk (512)
// so each off-heap chunk flushes directly to the visitor and stops on chunk 1
// as soon as the first max-epoch candidate fits.
func httpGiantStreamChunkSize(mockDb integrations.MockMemDb, keys ...string) int {
	if httpCompareBypassFastPaths.Load() {
		return 2048
	}
	if ep, epOK := integrations.MaxStartupBootEpochOf(mockDb, integrations.StartupCutoffOf(mockDb), models.HTTP, keys...); epOK && ep > 0 {
		return maxHTTPGiantStreamChunk
	}
	return 32
}

// matchGiantStrict handles proven-switch strict matching when the exact HTTP
// window cohort exceeds the resident threshold and streams off-heap chunks.
// Kept out of matchCascade so its streaming closures do not cause matchCascade
// locals to escape on the non-giant hot path.
func (h *HTTP) matchGiantStrict(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	perTestMocks []*models.Mock,
	residentPool []*models.Mock,
	comparedPool []*models.Mock,
	exactWinKey string,
	openOnly bool,
	strict strictNoise,
	statefulMocks bool,
	own func(*models.Mock) bool,
) (matched bool, served *models.Mock, diag *matchDiag, retry bool, err error) {
	live := liveDestination(ctx, input)
	sieve := newStrictSieve(input, strict)
	filterStrictChunk := func(raw []*models.Mock) []*models.Mock {
		ch := integrations.WithoutSpent(mockDb, raw)
		if openOnly {
			ch = filterHTTPOpenAtStop(ch)
		} else {
			ch = filterHTTPPrimary(ch)
		}
		if len(ch) == 0 {
			return nil
		}
		out := ch[:0]
		for _, m := range ch {
			if !hasVariables(m) {
				out = append(out, m)
			}
		}
		return out
	}
	if !openOnly && len(strict.url) == 0 && strict.body.Empty() &&
		!strict.noiseStrict &&
		(strict.absentNames == nil || (strict.absentNameOK() == nil && strict.effectiveAbsentBucket(ctx).Empty())) &&
		!envrewrite.Active(ctx) && !httpCompareBypassFastPaths.Load() {
		strictCopy := strict
		fMatched, fServed, fRetry, fErr := h.tryGiantExactOutsideFast(
			ctx, nil, input, mockDb, perTestMocks, exactWinKey, true, live, nil, own, nil, &strictCopy, statefulMocks,
			func(raw []*models.Mock, _ bool, _ *bool) []*models.Mock {
				return filterStrictChunk(raw)
			},
		)
		if fErr != nil {
			return false, nil, nil, false, fErr
		}
		if fRetry {
			return false, nil, nil, true, nil
		}
		if fMatched {
			return true, fServed, nil, false, nil
		}
	}
	// Homogeneous giant plain-write fast path: when DiskMocks ingest meta
	// inspected 100% of the cohort (bodyHashesComplete && uniform headers/host,
	// zero clocks/noise/redaction/data-free/login/body-dynamic hints) and
	// input's canonical plain body hash is provably absent, evaluate the
	// open-test repeat & dynamicval rules against a singleflight bounded
	// sample (<=32 mocks) instead of streaming 6,000+ disk mocks per caller.
	if !isDryMatch(ctx) && !openOnly && !strict.noiseStrict && len(strict.url) == 0 && strict.body.Empty() &&
		!envrewrite.Active(ctx) && !httpSetMayHaveRedactedURL(mockDb) &&
		!hasAnyHTTPMockMatchingMethodPath(perTestMocks, own, input.method, input.url.Path) &&
		httpGiantPlainWriteBodyAbsentInHomogeneousCohort(ctx, mockDb, input, httpCoarseKeyFromWindowKey(exactWinKey), nil, true) {
		exactN := unmaskedStrictNoise(strict)
		mockReplay := integrations.MockReplaySession(mockDb)
		if handled, repServed, repDiag, repRetry, repErr := h.strictTryRepeat(
			ctx, input, live, residentPool, comparedPool, mockDb, sieve, exactN, strict,
			statefulMocks, false, true, mockReplay, nil, nil,
		); handled {
			return repServed != nil, repServed, repDiag, repRetry, repErr
		}
		if sample, okSample := h.acquireHTTPGiantHomogeneousSample(
			ctx, mockDb, exactWinKey, openOnly, input.method, input.url.Path, "", filterStrictChunk,
		); okSample && len(sample) > 0 && h.hasAnyUnusedHTTPMock(mockDb, sample) {
			evalSample := h.compactHomogeneousEvalSample(mockDb, input, sample, 4)
			if !isHTTPShapeDataFreeFromAnswers(input, evalSample) {
				sv, ans, rty, dErr := h.strictDynamicValServeTransient(ctx, input, live, evalSample, own, mockDb, strict, statefulMocks)
				if dErr != nil {
					return false, nil, nil, false, dErr
				}
				if rty {
					return false, nil, nil, true, nil
				}
				if sv != nil {
					return true, sv, nil, false, nil
				}
				if ans != nil {
					return false, nil, &matchDiag{
						phase:      models.MatchPhaseExhausted,
						candidates: len(comparedPool),
						pool:       comparedPool,
						live:       &live,
						answered:   ans,
					}, false, nil
				}
				near, nErr := strictClosest(ctx, input, live, sample[:1], strict, h.verifying())
				if nErr != nil {
					return false, nil, nil, false, nErr
				}
				phase := models.MatchPhaseStrict
				if !near.route {
					phase = models.MatchPhaseSchema
				}
				d := &matchDiag{
					phase:               phase,
					candidates:          len(comparedPool),
					pool:                comparedPool,
					live:                &live,
					closest:             near.mock,
					differs:             near.diffs,
					outsidePauseRefused: true,
				}
				if near.mock != nil && near.route {
					d.schemaMatched = []*models.Mock{near.mock}
				}
				return false, nil, d, false, nil
			}
		}
	}
	var (
		bootInit         bool
		startupCutoff    time.Time
		maxBootEpoch     int
		maxBootKnown     bool
		firstFit         *models.Mock
		bestSlots        = -1
		bestTier         []*models.Mock
		loginCands       []*models.Mock
		hasLoginDiff     bool
		bestNear         nearest
		streamErr        error
		coarseStrictKey  = httpCoarseKeyFromWindowKey(exactWinKey)
		liveHStrict      = buildLiveHeaderLower(input.header)
		singleLoginStop  = len(perTestMocks) == 0 && !httpSetMayHaveRedactedURL(mockDb) && httpCohortSingleOrNoLogin(mockDb, coarseStrictKey)
		liveLoginAbsent  bool
		liveLoginChecked bool
	)
	strictGiantChunkSize := httpGiantStreamChunkSize(mockDb, exactWinKey)
	if sErr := mergeHTTPGiantChunksCtx(ctx, mockDb, perTestMocks, []string{exactWinKey}, strictGiantChunkSize, func(rawChunk []*models.Mock) bool {
		if !bootInit {
			// Read cutoff and max boot epoch after mergeHTTPGiantChunks has
			// snapshotted startup/session tiers so a concurrent staging cannot
			// leave a newly published epoch unobserved by this call.
			startupCutoff = integrations.StartupCutoffOf(mockDb)
			maxBootEpoch, maxBootKnown = integrations.MaxStartupBootEpochOf(mockDb, startupCutoff, models.HTTP, exactWinKey)
			bootInit = true
		}
		ch := filterStrictChunk(rawChunk)
		if len(ch) == 0 {
			return true
		}
		var fits []*models.Mock
		if !h.verifying() && !httpSetMayHaveRedactedURL(mockDb) && maxBootKnown && maxBootEpoch <= 0 && !hasLoginDiff && firstFit == nil {
			for i, m := range ch {
				if ctx.Err() != nil {
					streamErr = ctx.Err()
					return false
				}
				if m == nil || m.Spec.HTTPReq == nil || !sieve.mayBe(m) {
					continue
				}
				if strictFitsMock(ctx, input, live, m, strict) {
					if (own == nil || own(m)) && sameDestination(live, recordedDestination(m)) && len(loginHeaderDiffsFor(input, m, strict)) == 0 {
						firstFit = m
						return false
					}
					// First fit has non-exact login, cross-host, or unowned priority:
					// finish scanning the remaining chunk entries without double-checking ch[:i+1].
					fits = append(fits, m)
					rest, fErr := strictFits(ctx, input, live, ch[i+1:], strict, false)
					if fErr != nil {
						streamErr = fErr
						return false
					}
					fits = append(fits, rest...)
					break
				}
			}
		} else {
			var fErr error
			fits, fErr = strictFits(ctx, input, live, ch, strict, h.verifying())
			if fErr != nil {
				streamErr = fErr
				return false
			}
		}
		if len(fits) > 0 {
			chunkHasLoginDiff := false
			for _, f := range fits {
				if len(loginHeaderDiffsFor(input, f, strict)) > 0 {
					chunkHasLoginDiff = true
					break
				}
			}
			if httpSetMayHaveRedactedURL(mockDb) {
				chunkBest, chunkSlots := preferFewerRedactedURLFits(input, fits, strict.url)
				if bestSlots < 0 || chunkSlots < bestSlots {
					bestSlots = chunkSlots
					bestTier = append(bestTier[:0], chunkBest...)
					firstFit = nil
				} else if chunkSlots == bestSlots {
					bestTier = append(bestTier, chunkBest...)
				} else {
					return true
				}
				chunkBest = preferLatestStartupBoot(chunkBest, own, startupCutoff)
				if firstFit == nil || betterStartupBootCandidate(firstFit, chunkBest[0], own, startupCutoff) {
					firstFit = chunkBest[0]
				}
				if chunkHasLoginDiff {
					hasLoginDiff = true
				}
				// Only early-stop on a 0-slot (literal) fit without rotated
				// login headers; redacted or login-header-rotated fits must
				// scan remaining chunks so an exact value or free pair wins.
				if bestSlots == 0 && !hasLoginDiff && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(firstFit, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
					return false
				}
				return true
			}
			if chunkHasLoginDiff || hasLoginDiff {
				if !hasLoginDiff && firstFit != nil {
					// Preserve any exact-token fit discovered in an earlier
					// chunk (e.g. when maxBootEpoch > 0 prevented early-stop)
					// so Tier (a) exact value still outranks later rotated fits.
					loginCands = append(loginCands, firstFit)
				}
				hasLoginDiff = true
				loginCands = append(loginCands, fits...)
				if firstFit == nil {
					firstFit = fits[0]
				}
				if singleLoginStop && maxBootKnown && maxBootEpoch <= 0 {
					if !liveLoginChecked {
						inCohort, auth := httpCohortContainsLiveLogin(mockDb, coarseStrictKey, liveHStrict)
						liveLoginAbsent = auth && !inCohort
						liveLoginChecked = true
					}
					if liveLoginAbsent {
						return false
					}
				}
				return true
			}
			if maxBootKnown && maxBootEpoch <= 0 {
				firstFit = fits[0]
				return false
			}
			fits = preferLatestStartupBoot(fits, own, startupCutoff)
			if betterStartupBootCandidate(firstFit, fits[0], own, startupCutoff) {
				firstFit = fits[0]
			}
			if giantFitFinal(firstFit, own, startupCutoff, maxBootEpoch, maxBootKnown) {
				return false
			}
			return true
		}
		if firstFit != nil {
			return true
		}
		near, nErr := strictClosest(ctx, input, live, ch, strict, h.verifying())
		if nErr != nil {
			streamErr = nErr
			return false
		}
		if near.closerThan(bestNear) {
			bestNear = near
		}
		return true
	}); sErr != nil {
		return false, nil, nil, false, sErr
	}
	if streamErr != nil {
		return false, nil, nil, false, streamErr
	}
	if bestSlots > 0 {
		bestTier = preferLatestStartupBoot(bestTier, own, startupCutoff)
		if ambiguousRedactedURLFits(input, bestTier, strict.url, bestSlots) {
			return false, nil, nil, false, errAmbiguousRedactedURL
		}
	}
	var rollbackLogin func()
	var emitLoginNotice func(*models.Mock)
	if hasLoginDiff {
		pool := loginCands
		if httpSetMayHaveRedactedURL(mockDb) {
			pool = bestTier
		}
		pool = preferLatestStartupBoot(pool, own, startupCutoff)
		if own != nil {
			var ownPool []*models.Mock
			for _, m := range pool {
				if own(m) {
					ownPool = append(ownPool, m)
				}
			}
			if len(ownPool) > 0 {
				pool = ownPool
			}
		}
		if len(pool) > 0 {
			origPoolFirst := pool[0]
			var wallHeaders []string
			pool, wallHeaders, _ = h.filterLoginWallFits(ctx, input, live, pool, own, mockDb, strict)
			if len(pool) == 0 && len(wallHeaders) > 0 {
				reason := models.FormatLoginWallRefusalReason(wallHeaders)
				wallDiffs := make([]strictField, 0, len(wallHeaders))
				for _, hdr := range wallHeaders {
					wallDiffs = append(wallDiffs, strictField{
						diff: models.MockFieldDiff{Path: "header." + hdr, Kind: models.DiffKindValueChanged},
						why:  reason,
					})
				}
				return false, nil, &matchDiag{
					phase:         models.MatchPhaseStrict,
					candidates:    len(comparedPool),
					pool:          comparedPool,
					live:          &live,
					closest:       origPoolFirst,
					differs:       wallDiffs,
					schemaMatched: []*models.Mock{origPoolFirst},
				}, false, nil
			}
			if len(pool) == 0 {
				firstFit = nil
			} else {
				pool, rollbackLogin, emitLoginNotice = h.rankLoginHeaderFits(input, live, pool, mockDb, strict)
				if len(pool) == 0 {
					if rollbackLogin != nil {
						rollbackLogin()
						rollbackLogin = nil
					}
					firstFit = nil
				} else {
					firstFit = pool[0]
				}
			}
		}
	} else if firstFit != nil {
		origFirst := firstFit
		kept, wallHeaders, _ := h.filterLoginWallFits(ctx, input, live, []*models.Mock{firstFit}, own, mockDb, strict)
		if len(kept) == 0 && len(wallHeaders) > 0 {
			reason := models.FormatLoginWallRefusalReason(wallHeaders)
			wallDiffs := make([]strictField, 0, len(wallHeaders))
			for _, hdr := range wallHeaders {
				wallDiffs = append(wallDiffs, strictField{
					diff: models.MockFieldDiff{Path: "header." + hdr, Kind: models.DiffKindValueChanged},
					why:  reason,
				})
			}
			return false, nil, &matchDiag{
				phase:         models.MatchPhaseStrict,
				candidates:    len(comparedPool),
				pool:          comparedPool,
				live:          &live,
				closest:       origFirst,
				differs:       wallDiffs,
				schemaMatched: []*models.Mock{origFirst},
			}, false, nil
		}
		if len(kept) == 0 {
			firstFit = nil
		} else {
			// Even on exact-value giant fit, reserve the exact login header and
			// keep the changed-header notice emitter for non-login/host changes.
			_, rollbackLogin, emitLoginNotice = h.rankLoginHeaderFits(input, live, []*models.Mock{firstFit}, mockDb, strict)
		}
	}
	if firstFit == nil {
		// Door order on giant routes: before any changed-value dynamic pass,
		// check whether this exact live call was already answered earlier in
		// the open test (d1, d1, d2 -> 1, 1, 2 for reads; repeat write refused
		// without stealing d2). Use unmaskedStrictNoise when !strict.noiseStrict
		// so noise-marked fields match strictServeKnown's repeat semantics.
		if !isDryMatch(ctx) && !openOnly && ctx.Err() == nil {
			exactN := strict
			if !strict.noiseStrict {
				exactN = unmaskedStrictNoise(strict)
			}
			mockReplay := integrations.MockReplaySession(mockDb)
			if handled, repServed, repDiag, repRetry, repErr := h.strictTryRepeat(
				ctx, input, live, residentPool, comparedPool, mockDb, sieve, exactN, strict,
				statefulMocks, false, !strict.noiseStrict, mockReplay, nil, nil,
			); handled {
				return repServed != nil, repServed, repDiag, repRetry, repErr
			}
		}
		// On a giant route (>4096 recordings), an exact strict miss must still
		// run changed-value matching (dynamicval) chunk-by-chunk in bounded
		// memory (bypassing resident-only indexes and admitting only the single
		// winning mock via claim), rather than silently dropping dynamicval.
		if !isDryMatch(ctx) && !strict.noiseStrict && !openOnly && ctx.Err() == nil {
			var (
				dynServed   *models.Mock
				dynAnswered *answeredSequence
				dynRetry    bool
				dynErr      error
			)
			wantKnownFirst := requestHasClockDateOrTime(input)
			liveH := buildLiveHeaderLower(input.header)
			wantExactLoginFirst := wantKnownFirst && liveHasOutsideLoginHeader(input.header)
			var giantDefer *giantStrictDefer
			if wantKnownFirst || wantExactLoginFirst {
				giantDefer = &giantStrictDefer{
					wantExactLogin: wantExactLoginFirst,
					wantKnownZone:  wantKnownFirst,
					liveH:          liveH,
					now:            integrations.AppClockNow(mockDb, time.Now()),
					bestDateRank:   uint8(dynamicval.DateZoneRankMismatch + 1),
				}
			}
			streamErr := mergeHTTPGiantChunksCtx(ctx, mockDb, perTestMocks, []string{exactWinKey}, 2048, func(rawChunk []*models.Mock) bool {
				if err := ctx.Err(); err != nil {
					dynErr = err
					return false
				}
				ch := filterStrictChunk(rawChunk)
				if len(ch) == 0 {
					return true
				}
				sv, ans, rty, err := h.strictDynamicValServeTransientDeferred(ctx, input, live, ch, own, mockDb, strict, statefulMocks, giantDefer)
				if err != nil {
					dynErr = err
					return false
				}
				if rty {
					dynRetry = true
					return false
				}
				if ans != nil {
					dynAnswered = ans
					return false
				}
				if sv != nil {
					dynServed = sv
					return false
				}
				return true
			})
			if dynErr != nil {
				return false, nil, nil, false, dynErr
			}
			if streamErr != nil {
				return false, nil, nil, false, streamErr
			}
			if !dynRetry && dynServed == nil && dynAnswered == nil && giantDefer != nil && giantDefer.best != nil {
				sv, ans, rty, err := h.strictDynamicValServeTransient(ctx, input, live, []*models.Mock{giantDefer.best}, own, mockDb, strict, statefulMocks)
				if err != nil {
					return false, nil, nil, false, err
				}
				dynServed, dynAnswered, dynRetry = sv, ans, rty
			}
			if dynRetry {
				return false, nil, nil, true, nil
			}
			if dynServed != nil {
				return true, dynServed, nil, false, nil
			}
			if dynAnswered != nil {
				return false, nil, &matchDiag{
					phase:      models.MatchPhaseExhausted,
					candidates: len(comparedPool),
					pool:       comparedPool,
					live:       &live,
					answered:   dynAnswered,
				}, false, nil
			}
		}
		phase := models.MatchPhaseStrict
		if !bestNear.route {
			phase = models.MatchPhaseSchema
		}
		for _, r := range fieldReasons(bestNear.diffs) {
			if r.clock {
				h.Logger.Warn("a learned read of the application's clock does not hold", zap.String("mock", bestNear.mock.Name), zap.String("field", r.Field), zap.String("reason", r.Why))
				continue
			}
			h.Logger.Warn("a keploy.yml noise pattern does not excuse a field", zap.String("mock", bestNear.mock.Name), zap.String("field", r.Field), zap.String("reason", r.Why))
		}
		d := &matchDiag{phase: phase, candidates: len(comparedPool), pool: comparedPool, live: &live, closest: bestNear.mock, differs: bestNear.diffs}
		if bestNear.mock != nil && bestNear.route {
			d.schemaMatched = []*models.Mock{bestNear.mock}
		}
		return false, nil, d, false, nil
	}
	picked := firstFit
	var commit func()
	var answered *answeredSequence
	if statefulMocks && firstFit.TestModeInfo.Consume == models.ConsumeCursorSaturate {
		var cErr error
		picked, commit, answered, cErr = h.resolveGiantStrictCursor(ctx, input, live, sieve, firstFit, perTestMocks, exactWinKey, filterStrictChunk, own, mockDb, strict)
		if cErr != nil {
			if rollbackLogin != nil {
				rollbackLogin()
			}
			return false, nil, nil, false, cErr
		}
		if answered != nil {
			if rollbackLogin != nil {
				rollbackLogin()
			}
			return false, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
		}
	}
	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && isReadOnlyHTTPMock(picked) && !mockHasDifferingLoginHeader(input, picked, strict) {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	sv, claimed, cErr := h.claim(claimCtx, picked, mockDb, nil, nil)
	if cErr != nil {
		if rollbackLogin != nil {
			rollbackLogin()
		}
		return false, nil, nil, false, cErr
	}
	if !claimed {
		if rollbackLogin != nil {
			rollbackLogin()
		}
		return false, nil, nil, true, nil
	}
	if strict.absent != nil {
		if absentOK := strict.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, strict.header, strict.headerPats, absentOK); len(keys) > 0 {
				strict.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if strict.absentNames != nil {
		absentBucket := strict.effectiveAbsentBucket(ctx)
		absentNames := strict.absentNameOK()
		if absentNames != nil || !absentBucket.Empty() {
			if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), strict.header, strict.headerPats, strict.absentVerdictFor(picked), absentNames, absentBucket); len(exc) > 0 {
				strict.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
			}
		}
	}
	if sv != nil && input.method != http.MethodGet && input.method != http.MethodHead && requestHasClockDateOrTime(input) {
		if bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb); bindingStore != nil && testStamp != 0 {
			lk, hasLK := liveCallRepeatKey(input, live)
			bindingStore.recordExactWrite(testStamp, lk, hasLK, picked)
		}
	}
	if sv != nil && (input.method == http.MethodGet || input.method == http.MethodHead) &&
		input.url != nil && (input.url.RawQuery != "" || len(input.body) > 0) {
		if bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb); bindingStore != nil && testStamp != 0 {
			bindingStore.recordLiveServedRead(testStamp, input, live, picked, sv, nil, true, integrations.AppClockNow(mockDb, time.Now().UTC()))
		}
	}
	if commit != nil {
		commit()
	}
	if emitLoginNotice != nil {
		emitLoginNotice(sv)
	}
	return true, sv, nil, false, nil
}

// matchGiantLax handles giant-cohort streaming (!KEPLOY_PROVEN) using the real
// mockDb (zero wrapper, preserving SpentReader/SequenceViewer/MockCursor/
// TestOwner/WithoutKept/S12Background/m.startup) and strict pass-tier priority
// across all chunks:
//  1. Exact-URL pass first (resident if !exactGiant, else exact-body across all
//     exactKey chunks before any exact-URL lax fallback);
//  2. Coarse dynamic-ID pass only if exact-URL found zero match and
//     autoURLDynamic is enabled.
//
// Kept out of matchCascade (and constructing its own noiseEngine) so its
// streaming closures do not cause matchCascade's locals to escape on the
// non-giant hot path.
func (h *HTTP) matchGiantLax(
	ctx context.Context,
	how *servedAs,
	input *req,
	mockDb integrations.MockMemDb,
	perTestMocks []*models.Mock,
	unfilteredMocks []*models.Mock,
	comparedPool []*models.Mock,
	exactWinKey string,
	coarseWinKey string,
	bodyWinKey string,
	exactGiant bool,
	coarseGiant bool,
	bodyGiant bool,
	outsideTest bool,
	openOnly bool,
	own func(*models.Mock) bool,
	endTurn func(),
	schemaNoiseDetection bool,
	schemaNoiseStrict bool,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
	autoURLDynamic bool,
	statefulMocks bool,
	mockCorrelation bool,
) (outCtx context.Context, outEndTurn func(), matched bool, served *models.Mock, diag *matchDiag, retry bool, tryBg bool, err error) {
	noiseEngine := mocknoise.New(h.MockNoise(), schemaNoiseDetection, schemaNoiseStrict)
	localEndTurn := endTurn

	outsidePinned, _ := outsideTestPinned(ctx)
	outsideCallGiant := outsideTest || outsidePinned
	liveDestGiant := liveDestination(ctx, input)
	hostScopedGiant := outsideCallGiant && (liveDestGiant.host != "" || liveDestGiant.key != "")
	redactOnGiant := httpSetMayHaveRedactedURL(mockDb)
	narrowWriteGiant := outsideCallGiant && isNarrowOutsideHTTPWrite(input)
	var (
		writeWindowsGiant integrations.TestWindows
		writePoolsGiant   integrations.PoolMembership
		writeOwnerGiant   integrations.TestOwnership
	)
	if narrowWriteGiant {
		writeWindowsGiant, _ = mockDb.(integrations.TestWindows)
		writePoolsGiant, _ = mockDb.(integrations.PoolMembership)
		writeOwnerGiant, _ = mockDb.(integrations.TestOwnership)
	}
	filterOutsideGiant := func(sm []*models.Mock, dynID bool) []*models.Mock {
		if !outsideCallGiant || !dynID || len(sm) == 0 || !hasOutsideGuardPhaseInfo(mockDb) {
			return sm
		}
		strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
		inGap := isOutsideCallInGap(mockDb)
		chunkReadMemo := newOutsideReadPoolMemo(ctx)
		out := make([]*models.Mock, 0, len(sm))
		for _, m := range sm {
			if m == nil {
				continue
			}
			if mockMatchesExactPathAndQuery(input, m) || isHTTPDataFreeWrite(input, m) {
				out = append(out, m)
			} else if isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m) {
				if h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, liveDestGiant, m, strictN, sm, chunkReadMemo) {
					out = append(out, m)
				}
			} else if h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDestGiant, m, strictN, inGap) {
				out = append(out, m)
			}
		}
		return out
	}

	filterChunk := func(raw []*models.Mock, sameHostOnly bool, sawOtherHost *bool) []*models.Mock {
		ch := integrations.WithoutSpent(mockDb, raw)
		if openOnly {
			ch = filterHTTPOpenAtStop(ch)
		} else {
			ch = filterHTTPPrimary(ch)
		}
		if !sameHostOnly || len(ch) == 0 {
			return ch
		}
		same := make([]*models.Mock, 0, len(ch))
		for _, m := range ch {
			if sameDestination(liveDestGiant, recordedDestination(m)) {
				same = append(same, m)
			} else if sawOtherHost != nil {
				*sawOtherHost = true
			}
		}
		return same
	}
	// Helper: try exact-body match across all canonical chunks of streamKeys
	// BEFORE any fuzzy/schema fallback runs on chunk #1 (Failure Mode B).
	// For stateful ConsumeCursorSaturate mocks, resolveGiantLaxCursor walks
	// mergeHTTPGiantByReqTime in O(1) RAM so cursor indices advance cleanly
	// across all chunks and never drop SortOrder-bumped resident mocks.
	streamExactBody := func(streamKeys []string, dynID bool, sameHostOnly bool, sawOtherHost *bool, sawAnyEligible *bool, preloadedNarrow []*models.Mock, bootEpochKeys []string) (matched bool, served *models.Mock, diag *matchDiag, retry bool, sawSchema bool, err error) {
		if len(bootEpochKeys) == 0 {
			bootEpochKeys = streamKeys
		}
		if exactGiant && !dynID && !openOnly && len(preloadedNarrow) == 0 &&
			len(urlNoise) == 0 && len(userBodyNoise) == 0 && !schemaNoiseStrict &&
			len(streamKeys) == 1 && streamKeys[0] == exactWinKey {
			if fMatched, fServed, fRetry, fErr := h.tryGiantExactOutsideFast(
				ctx, how, input, mockDb, perTestMocks, exactWinKey, sameHostOnly, liveDestGiant, sawOtherHost, own, headerNoise, nil, statefulMocks, filterChunk,
			); fErr != nil {
				return false, nil, nil, false, false, fErr
			} else if fRetry {
				return false, nil, nil, true, false, nil
			} else if fMatched {
				return true, fServed, nil, false, true, nil
			}
		}
		var (
			bootInit         bool
			startupCutoff    time.Time
			maxBootEpoch     int
			maxBootKnown     bool
			best             *models.Mock
			bestExactLogin   bool
			bestSlots        = -1
			bestFromPass1    bool
			bestTier         []*models.Mock
			unnoisedLitBest  *models.Mock
			minFallbackSlots = -1
			streamCallBody   = callBodyRead{raw: input.body}
			urlRes           []*regexp.Regexp
			urlResBuilt      bool
			streamErr        error
			wantDateRank     = requestHasClockDateOrTime(input)
			bestDateRank     = uint8(dynamicval.DateZoneRankMismatch + 1)
			dateNow          time.Time
			dateStrictN      strictNoise
			dateRankInit     bool
		)
		initDateRank := func() {
			if !dateRankInit {
				dateNow = integrations.AppClockNow(mockDb, time.Now())
				dateStrictN = h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
				dateRankInit = true
			}
		}
		liveHStream := buildLiveHeaderLower(input.header)
		liveHasPersonStream := models.RequestPersonIdentity(liveHStream, string(input.body)) != ""
		liveHasLoginStream := liveHasOutsideLoginHeader(input.header) || liveHasPersonStream
		wantExactLoginStream := liveHasLoginStream
		if wantExactLoginStream && len(perTestMocks) == 0 {
			if inCohort, auth := httpCohortContainsLiveLogin(mockDb, coarseWinKey, liveHStream); auth && !inCohort {
				wantExactLoginStream = false
			} else if !auth && liveHasSigV4Authorization(liveHStream) {
				wantExactLoginStream = false
			}
		}
		exactGiantChunkSize := httpGiantStreamChunkSize(mockDb, streamKeys...)
		visitExactChunk := func(raw []*models.Mock) bool {
			if !bootInit {
				startupCutoff = integrations.StartupCutoffOf(mockDb)
				maxBootEpoch, maxBootKnown = integrations.MaxStartupBootEpochOf(mockDb, startupCutoff, models.HTTP, bootEpochKeys...)
				bootInit = true
			}
			ch := filterChunk(raw, sameHostOnly, sawOtherHost)
			if len(ch) == 0 {
				return true
			}
			if sawAnyEligible != nil {
				if narrowWriteGiant {
					for _, cm := range ch {
						if outsideMockBelongsToNoTest(cm, writeOwnerGiant, writePoolsGiant, writeWindowsGiant) {
							*sawAnyEligible = true
							break
						}
					}
				} else {
					*sawAnyEligible = true
				}
			}
			sm, mErr := h.SchemaMatch(ctx, input, ch, headerNoise, urlNoise, dynID)
			if mErr != nil {
				streamErr = mErr
				return false
			}
			sm = filterOutsideGiant(sm, dynID)
			if len(sm) == 0 {
				return true
			}
			sawSchema = true
			heldFn := func(m *models.Mock) bool {
				return len(noiseEngine.PatternDrift(m, input.body, userBodyNoise)) == 0
			}
			if redactOnGiant {
				if !urlResBuilt {
					urlRes, urlResBuilt = compileURLNoise(h.Logger, urlNoise), true
				}
				if !maxBootKnown || maxBootEpoch > 0 {
					sm = preferLatestStartupBoot(sm, own, startupCutoff)
				}
				sortByRedactedURLSlots(input, sm, urlRes)
				p1, p2, unnoised := h.exactBodyChunkForRedactionCtx(ctx, input, urlRes, sm, heldFn)
				if !bestFromPass1 && len(unnoised) > 0 {
					if !maxBootKnown || maxBootEpoch > 0 {
						unnoised = preferLatestStartupBoot(unnoised, own, startupCutoff)
					}
					if unnoisedLitBest == nil || betterStartupBootCandidate(unnoisedLitBest, unnoised[0], own, startupCutoff) {
						unnoisedLitBest = unnoised[0]
					}
				}
				if minFallbackSlots != 0 {
					var fbPeers []*models.Mock
					for _, m := range sm {
						slots := httpURLRedactedSlots(input, m, urlRes)
						if minFallbackSlots < 0 || slots < minFallbackSlots {
							fbPeers = append(fbPeers, m)
						}
					}
					if len(fbPeers) > 0 {
						fbPeers = integrations.WithoutKept(mockDb, fbPeers)
					}
					if len(fbPeers) > 0 {
						for _, m := range h.sameCallBodies(fbPeers, streamCallBody.get(), userBodyNoise) {
							if s := httpURLRedactedSlots(input, m, urlRes); minFallbackSlots < 0 || s < minFallbackSlots {
								minFallbackSlots = s
							}
						}
						if minFallbackSlots != 0 && mockCorrelation && !exactMatchingForCtx(ctx, mockDb) && len(input.body) > 0 {
							for _, ch := range h.correlationMatches(input.body, fbPeers, true) {
								if s := httpURLRedactedSlots(input, ch.mock, urlRes); minFallbackSlots < 0 || s < minFallbackSlots {
									minFallbackSlots = s
								}
							}
						}
					}
				}
				var matchedBodies []*models.Mock
				fromPass1 := false
				if len(p1) > 0 {
					matchedBodies = p1
					fromPass1 = true
				} else if !bestFromPass1 && len(p2) > 0 {
					matchedBodies = p2
				}
				if len(matchedBodies) == 0 {
					return true
				}
				chunkBest, chunkSlots := preferFewerRedactedURLFits(input, matchedBodies, urlRes)
				if (fromPass1 && !bestFromPass1) || bestSlots < 0 || chunkSlots < bestSlots {
					bestFromPass1 = fromPass1
					bestSlots = chunkSlots
					bestTier = append(bestTier[:0], chunkBest...)
					best = nil
				} else if fromPass1 == bestFromPass1 && chunkSlots == bestSlots {
					bestTier = append(bestTier, chunkBest...)
				} else {
					return true
				}
				if !maxBootKnown || maxBootEpoch > 0 {
					chunkBest = preferLatestStartupBoot(chunkBest, own, startupCutoff)
				}
				if wantDateRank {
					initDateRank()
					chunkBest = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, liveDestGiant, dateStrictN, chunkBest, dateNow)
				}
				if wantExactLoginStream {
					if exactLoginCands := filterExactLoginFits(chunkBest, liveHStream); len(exactLoginCands) > 0 {
						chunkBest = exactLoginCands
						candRank := uint8(0)
						if wantDateRank {
							candRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, chunkBest[0], dateStrictN, dateNow)
						}
						if !bestExactLogin || best == nil || (wantDateRank && candRank < bestDateRank) || ((!wantDateRank || candRank == bestDateRank) && betterStartupBootCandidate(best, chunkBest[0], own, startupCutoff)) {
							best = chunkBest[0]
							bestExactLogin = true
							bestDateRank = candRank
						}
					} else if !bestExactLogin {
						candRank := uint8(0)
						if wantDateRank {
							candRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, chunkBest[0], dateStrictN, dateNow)
						}
						if best == nil || (wantDateRank && candRank < bestDateRank) || ((!wantDateRank || candRank == bestDateRank) && betterStartupBootCandidate(best, chunkBest[0], own, startupCutoff)) {
							best = chunkBest[0]
							bestDateRank = candRank
						}
					}
				} else {
					candRank := uint8(0)
					if wantDateRank {
						candRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, chunkBest[0], dateStrictN, dateNow)
					}
					if best == nil || (wantDateRank && candRank < bestDateRank) || ((!wantDateRank || candRank == bestDateRank) && betterStartupBootCandidate(best, chunkBest[0], own, startupCutoff)) {
						best = chunkBest[0]
						bestDateRank = candRank
					}
				}
				if (!wantDateRank || bestDateRank == dynamicval.DateZoneRankKnownZone) && (!wantExactLoginStream || bestExactLogin) && bestFromPass1 && bestSlots == 0 && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(best, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
					return false
				}
				return true
			}
			if !maxBootKnown || maxBootEpoch > 0 {
				sm = preferLatestStartupBoot(sm, own, startupCutoff)
			}
			okB, cand := h.exactBodyMatch(input.body, sm, heldFn)
			if !okB {
				return true
			}
			// Only rank candidates that actually matched the exact body (zero
			// httpMockDateZoneRank calls on non-matching chunks).
			if wantDateRank || wantExactLoginStream {
				var eqCands []*models.Mock
				if len(sm) > 1 {
					for _, cm := range sm {
						if okOne, _ := h.exactBodyMatch(input.body, []*models.Mock{cm}, heldFn); okOne {
							eqCands = append(eqCands, cm)
						}
					}
				}
				if len(eqCands) == 0 {
					eqCands = []*models.Mock{cand}
				}
				if wantExactLoginStream {
					if exactLoginCands := filterExactLoginFits(eqCands, liveHStream); len(exactLoginCands) > 0 {
						eqCands = exactLoginCands
					}
				}
				if wantDateRank && len(eqCands) > 1 {
					initDateRank()
					eqCands = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, liveDestGiant, dateStrictN, eqCands, dateNow)
				}
				cand = eqCands[0]
			}
			candRank := uint8(0)
			if wantDateRank {
				initDateRank()
				candRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, cand, dateStrictN, dateNow)
			}
			if wantExactLoginStream {
				candExact := anyFitHasExactLogin([]*models.Mock{cand}, liveHStream)
				if candExact {
					if !bestExactLogin || best == nil || (wantDateRank && candRank < bestDateRank) || ((!wantDateRank || candRank == bestDateRank) && betterStartupBootCandidate(best, cand, own, startupCutoff)) {
						best = cand
						bestExactLogin = true
						bestDateRank = candRank
					}
					if (!wantDateRank || bestDateRank == dynamicval.DateZoneRankKnownZone) && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(best, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
						return false
					}
					return true
				}
				if !bestExactLogin && (best == nil || (wantDateRank && candRank < bestDateRank) || ((!wantDateRank || candRank == bestDateRank) && betterStartupBootCandidate(best, cand, own, startupCutoff))) {
					best = cand
					bestDateRank = candRank
				}
				return true
			}
			if best == nil || (wantDateRank && candRank < bestDateRank) || ((!wantDateRank || candRank == bestDateRank) && betterStartupBootCandidate(best, cand, own, startupCutoff)) {
				best = cand
				bestDateRank = candRank
			}
			if (!wantDateRank || bestDateRank == dynamicval.DateZoneRankKnownZone) && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(best, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
				return false
			}
			return true
		}
		if len(preloadedNarrow) > 0 {
			visitExactChunk(preloadedNarrow)
		} else if sErr := mergeHTTPGiantChunksCtx(ctx, mockDb, perTestMocks, streamKeys, exactGiantChunkSize, visitExactChunk); sErr != nil {
			return false, nil, nil, false, sawSchema, sErr
		}
		if streamErr != nil {
			return false, nil, nil, false, sawSchema, streamErr
		}
		if best != nil && !bestFromPass1 && bestSlots > 0 && unnoisedLitBest != nil {
			best = unnoisedLitBest
			bestSlots = 0
			bestTier = []*models.Mock{unnoisedLitBest}
		}
		if best != nil && bestSlots > 0 && minFallbackSlots >= 0 && minFallbackSlots < bestSlots {
			return false, nil, nil, false, sawSchema, nil
		}
		if bestSlots > 0 {
			bestTier = preferLatestStartupBoot(bestTier, own, startupCutoff)
			if ambiguousRedactedURLFits(input, bestTier, urlRes, bestSlots) {
				return false, nil, nil, false, sawSchema, errAmbiguousRedactedURL
			}
		}
		if best == nil {
			return false, nil, nil, false, sawSchema, nil
		}
		var (
			commitCursor func()
			answered     *answeredSequence
		)
		if statefulMocks && best.TestModeInfo.Consume == models.ConsumeCursorSaturate && best.Spec.HTTPReq != nil {
			var cErr error
			best, commitCursor, answered, cErr = h.resolveGiantLaxCursor(ctx, input, best, perTestMocks, streamKeys, func(raw []*models.Mock) []*models.Mock {
				ch := filterChunk(raw, sameHostOnly, nil)
				if bestExactLogin {
					ch = filterExactLoginFits(ch, liveHStream)
				}
				return ch
			}, own, mockDb, headerNoise, urlNoise, dynID)
			if cErr != nil {
				return false, nil, nil, false, sawSchema, cErr
			}
			if answered != nil {
				return false, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, answered: answered}, false, sawSchema, nil
			}
		}
		sv, claimed, cErr := h.claim(context.WithValue(ctx, keepForRepeatsKey{}, true), best, mockDb, nil, nil)
		if cErr != nil {
			return false, nil, nil, false, sawSchema, cErr
		}
		if !claimed {
			return false, nil, nil, true, sawSchema, nil
		}
		recordServedAbsentExcusedForHTTP(ctx, mockDb, best, input, headerNoise, false)
		if commitCursor != nil {
			commitCursor()
		}
		noteServedAs(how, dynID, false)
		return true, sv, nil, false, sawSchema, nil
	}
	// Helper: 3-tier cross-chunk lax matching in O(1) RAM:
	//  Tier 1: correlationMatch (first match across all chunks wins immediately);
	//  Tier 2: JSON PerformBodyMatch (+ optional strict noise) / non-JSON strict
	//          + sameCallBodies (first sameCall match across all chunks beats any
	//          fuzzy match in an earlier chunk);
	//  Tier 3: global best performFuzzyMatch across all chunks (pairwise O(1) RAM).
	streamLax := func(streamKeys []string, dynID bool, sameHostOnly bool, sawOtherHost *bool, sawAnyEligible *bool, preloadedNarrow []*models.Mock, bootEpochKeys []string) (matched bool, served *models.Mock, lastDiag *matchDiag, retry bool, err error) {
		if len(bootEpochKeys) == 0 {
			bootEpochKeys = streamKeys
		}
		if localEndTurn == nil {
			turn, end, aErr := admit(ctx, input.client, int64(len(input.body)))
			localEndTurn = end
			if aErr != nil {
				return false, nil, nil, false, aErr
			}
			ctx = turn
		}
		callBody := callBodyRead{raw: input.body}
		isJSON := pkg.IsJSON(input.body)
		wantCorr := mockCorrelation && !exactMatchingForCtx(ctx, mockDb)

		if outsideCallGiant && !dynID && len(preloadedNarrow) == 0 && isNarrowOutsideHTTPWrite(input) && hasOutsideGuardPhaseInfo(mockDb) &&
			len(streamKeys) == 1 && !hasAnyHTTPMockMatchingMethodPath(perTestMocks, own, input.method, input.url.Path) &&
			httpGiantPlainWriteBodyAbsentInHomogeneousCohort(ctx, mockDb, input, coarseWinKey, urlNoise, len(userBodyNoise) == 0) {
			refused, rErr := h.tryGiantHomogeneousGapWriteRefusal(
				ctx, input, liveDestGiant, mockDb, streamKeys[0], openOnly, sameHostOnly, sawOtherHost,
				headerNoise, userBodyNoise, urlNoise, filterChunk,
			)
			if rErr != nil {
				return false, nil, nil, false, rErr
			}
			if refused {
				if sawAnyEligible != nil {
					*sawAnyEligible = true
				}
				return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true}, false, nil
			}
		}

		if outsideCallGiant && isNarrowOutsideHTTPWrite(input) && hasOutsideGuardPhaseInfo(mockDb) {
			strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			claims := outsidePauseClaimsFor(mockDb)
			claimOne := func(cand *models.Mock) (*models.Mock, bool, error) {
				if cand == nil {
					return nil, false, nil
				}
				if !claims.tryReserve(cand.Name) {
					return nil, false, nil
				}
				sv, claimed, cErr := h.claim(ctx, cand, mockDb, nil, nil)
				if cErr != nil {
					claims.unreserve(cand.Name)
					return nil, false, cErr
				}
				if !claimed {
					claims.unreserve(cand.Name)
					return nil, false, nil
				}
				return sv, true, nil
			}
			// Always pass the full cohort (perTestMocks, streamKeys) to
			// matchGiantOutsidePause so cohort-wide refusal guards
			// (outsideEnvOrServiceDiffBlocked, shapeAllDataFree, allPureReceipt)
			// inspect every sibling recording rather than a narrow-key subset.
			pAct, pServed, pNonConsuming, pErr := h.matchGiantOutsidePause(ctx, input, liveDestGiant, mockDb, perTestMocks, streamKeys, func(raw []*models.Mock) []*models.Mock {
				return filterChunk(raw, sameHostOnly, sawOtherHost)
			}, headerNoise, userBodyNoise, urlNoise, strictN, dynID, claimOne)
			if pErr != nil {
				return false, nil, nil, false, pErr
			}
			switch pAct {
			case integrations.OutsidePauseRefuse:
				return false, nil, &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true}, false, nil
			case integrations.OutsidePauseServe:
				if pServed != nil {
					if how != nil && pNonConsuming {
						how.nonConsumingRuleA = true
					}
					noteServedAs(how, dynID, false)
					return true, pServed, nil, false, nil
				}
			}
		}

		var (
			bootInit           bool
			startupCutoff      time.Time
			maxBootEpoch       int
			maxBootKnown       bool
			corrBest           *models.Mock
			corrBindings       map[string]string
			corrSlots          = -1
			corrTier           []*models.Mock
			sameCallBest       *models.Mock
			sameCallSlots      = -1
			sameCallTier       []*models.Mock
			singleBodyBest     *models.Mock
			totalBodyMatched   int
			fuzzyBest          *models.Mock
			fuzzySlots         = -1
			fuzzyTier          []*models.Mock
			urlRes             []*regexp.Regexp
			urlResBuilt        bool
			totalShortListed   int
			sawSchema          bool
			sawAfterKept       bool
			sawBeforeStrict    bool
			sawBodyMatched     bool
			streamErr          error
			wantDateRank       = requestHasClockDateOrTime(input)
			liveHLax           = buildLiveHeaderLower(input.header)
			wantExactLoginLax  = liveHasOutsideLoginHeader(input.header)
			corrExactLogin     bool
			sameCallExactLogin bool
			fuzzyExactLogin    bool
			fuzzyScoreBest     fuzzyScore
			fuzzyDateRankKnown bool
			corrDateRank       = uint8(dynamicval.DateZoneRankMismatch + 1)
			sameCallDateRank   = uint8(dynamicval.DateZoneRankMismatch + 1)
			fuzzyDateRank      = uint8(dynamicval.DateZoneRankMismatch + 1)
			laxDateNow         time.Time
			laxDateStrictN     strictNoise
			laxDateInit        bool
		)
		initLaxDateRank := func() {
			if !laxDateInit {
				laxDateNow = integrations.AppClockNow(mockDb, time.Now())
				laxDateStrictN = h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
				laxDateInit = true
			}
		}
		isLaxExactLogin := func(m *models.Mock) bool {
			return !wantExactLoginLax || anyFitHasExactLogin([]*models.Mock{m}, liveHLax)
		}
		orderLaxLoginBeforeDate := func(list []*models.Mock) []*models.Mock {
			if len(list) <= 1 {
				return list
			}
			if wantExactLoginLax {
				var exactL, otherL []*models.Mock
				for _, cm := range list {
					if anyFitHasExactLogin([]*models.Mock{cm}, liveHLax) {
						exactL = append(exactL, cm)
					} else {
						otherL = append(otherL, cm)
					}
				}
				if len(exactL) > 0 && len(otherL) > 0 {
					if wantDateRank {
						initLaxDateRank()
						exactL = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, liveDestGiant, laxDateStrictN, exactL, laxDateNow)
						otherL = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, liveDestGiant, laxDateStrictN, otherL, laxDateNow)
					}
					return append(exactL, otherL...)
				}
			}
			if wantDateRank {
				initLaxDateRank()
				return h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, liveDestGiant, laxDateStrictN, list, laxDateNow)
			}
			return list
		}
		exactGiantChunkSize := httpGiantStreamChunkSize(mockDb, streamKeys...)
		visitLaxChunk := func(raw []*models.Mock) bool {
			if !bootInit {
				startupCutoff = integrations.StartupCutoffOf(mockDb)
				maxBootEpoch, maxBootKnown = integrations.MaxStartupBootEpochOf(mockDb, startupCutoff, models.HTTP, bootEpochKeys...)
				bootInit = true
			}
			ch := filterChunk(raw, sameHostOnly, sawOtherHost)
			if len(ch) == 0 {
				return true
			}
			if sawAnyEligible != nil {
				if narrowWriteGiant {
					for _, cm := range ch {
						if outsideMockBelongsToNoTest(cm, writeOwnerGiant, writePoolsGiant, writeWindowsGiant) {
							*sawAnyEligible = true
							break
						}
					}
				} else {
					*sawAnyEligible = true
				}
			}
			sm, mErr := h.SchemaMatch(ctx, input, ch, headerNoise, urlNoise, dynID)
			if mErr != nil {
				streamErr = mErr
				return false
			}
			sm = filterOutsideGiant(sm, dynID)
			if len(sm) == 0 {
				return true
			}
			if outsideCallGiant && hasOutsideGuardPhaseInfo(mockDb) {
				strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
				if isNarrowOutsideHTTPWrite(input) {
					sm = h.filterOutsideChangedWriteCandidates(ctx, input, liveDestGiant, mockDb, strictN, sm)
				} else {
					inGap := isOutsideCallInGap(mockDb)
					servedTracker := servedInReplayFor(mockDb)
					oneLoginTr := h.oneLoginCITrackerFor(mockDb)
					enforceSingle := isReadOnlyOrLookupHTTPInput(input) || dynID
					chunkReadMemo := newOutsideReadPoolMemo(ctx)
					kept := make([]*models.Mock, 0, len(sm))
					for _, m := range sm {
						if m == nil {
							continue
						}
						if h.allowOutsideChangedValueForMockPrechecked(ctx, mockDb, input, liveDestGiant, m, strictN, servedTracker, oneLoginTr, inGap, enforceSingle, false, false, chunkReadMemo) {
							kept = append(kept, m)
						}
					}
					sm = kept
				}
				if len(sm) == 0 {
					return true
				}
			}
			sawSchema = true
			sm = integrations.WithoutKept(mockDb, sm)
			if len(sm) == 0 {
				return true
			}
			sm = filterHTTPMayServeCandidates(ctx, mockDb, input, sm, nil)
			if len(sm) == 0 {
				return true
			}
			sawAfterKept = true
			if !maxBootKnown || maxBootEpoch > 0 {
				sm = preferLatestStartupBoot(sm, own, startupCutoff)
			}
			if redactOnGiant {
				if !urlResBuilt {
					urlRes, urlResBuilt = compileURLNoise(h.Logger, urlNoise), true
				}
				sortByRedactedURLSlots(input, sm, urlRes)
			}

			// Tier 1: correlation match (highest priority across all chunks).
			if wantCorr {
				if redactOnGiant {
					if corrHits := h.correlationMatches(input.body, sm, true); len(corrHits) > 0 {
						corrMocks := make([]*models.Mock, len(corrHits))
						bindingsByMock := make(map[*models.Mock]map[string]string, len(corrHits))
						for i, ch := range corrHits {
							corrMocks[i] = ch.mock
							bindingsByMock[ch.mock] = ch.bindings
						}
						chunkBest, chunkSlots := preferFewerRedactedURLFits(input, corrMocks, urlRes)
						if corrSlots < 0 || chunkSlots < corrSlots {
							corrSlots = chunkSlots
							corrTier = append(corrTier[:0], chunkBest...)
							corrBest = nil
							corrBindings = nil
						} else if chunkSlots == corrSlots {
							corrTier = append(corrTier, chunkBest...)
						}
						if chunkSlots == corrSlots {
							if !maxBootKnown || maxBootEpoch > 0 {
								chunkBest = preferLatestStartupBoot(chunkBest, own, startupCutoff)
							}
							if wantDateRank || wantExactLoginLax {
								chunkBest = orderLaxLoginBeforeDate(chunkBest)
							}
							cExact := isLaxExactLogin(chunkBest[0])
							cRank := uint8(0)
							if wantDateRank {
								initLaxDateRank()
								cRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, chunkBest[0], laxDateStrictN, laxDateNow)
							}
							betterCorr := corrBest == nil ||
								(wantExactLoginLax && cExact && !corrExactLogin) ||
								((!wantExactLoginLax || cExact == corrExactLogin) &&
									((wantDateRank && cRank < corrDateRank) ||
										((!wantDateRank || cRank == corrDateRank) && betterStartupBootCandidate(corrBest, chunkBest[0], own, startupCutoff))))
							if betterCorr {
								corrBest = chunkBest[0]
								corrBindings = bindingsByMock[corrBest]
								corrExactLogin = cExact
								corrDateRank = cRank
							}
							if (!wantExactLoginLax || corrExactLogin) && (!wantDateRank || corrDateRank == dynamicval.DateZoneRankKnownZone) && corrSlots == 0 && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(corrBest, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
								return false
							}
						}
					}
				} else if wantDateRank || wantExactLoginLax {
					if corrHits := h.correlationMatches(input.body, sm, true); len(corrHits) > 0 {
						corrMocks := make([]*models.Mock, len(corrHits))
						bindingsByMock := make(map[*models.Mock]map[string]string, len(corrHits))
						for i, ch := range corrHits {
							corrMocks[i] = ch.mock
							bindingsByMock[ch.mock] = ch.bindings
						}
						corrMocks = orderLaxLoginBeforeDate(corrMocks)
						bestC := corrMocks[0]
						bindings := bindingsByMock[bestC]
						cExact := isLaxExactLogin(bestC)
						cRank := uint8(0)
						if wantDateRank {
							initLaxDateRank()
							cRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, bestC, laxDateStrictN, laxDateNow)
						}
						betterCorr := corrBest == nil ||
							(wantExactLoginLax && cExact && !corrExactLogin) ||
							((!wantExactLoginLax || cExact == corrExactLogin) &&
								((wantDateRank && cRank < corrDateRank) ||
									((!wantDateRank || cRank == corrDateRank) && betterStartupBootCandidate(corrBest, bestC, own, startupCutoff))))
						if betterCorr {
							corrBest = bestC
							corrBindings = bindings
							corrExactLogin = cExact
							corrDateRank = cRank
						}
						if (!wantExactLoginLax || corrExactLogin) && (!wantDateRank || corrDateRank == dynamicval.DateZoneRankKnownZone) && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(corrBest, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
							return false
						}
					}
				} else if okC, bestC, bindings := h.correlationMatch(input.body, sm, true); okC {
					cExact := isLaxExactLogin(bestC)
					cRank := uint8(0)
					betterCorr := corrBest == nil ||
						(wantExactLoginLax && cExact && !corrExactLogin) ||
						((!wantExactLoginLax || cExact == corrExactLogin) &&
							((wantDateRank && cRank < corrDateRank) ||
								((!wantDateRank || cRank == corrDateRank) && betterStartupBootCandidate(corrBest, bestC, own, startupCutoff))))
					if betterCorr {
						corrBest = bestC
						corrBindings = bindings
						corrExactLogin = cExact
						corrDateRank = cRank
					}
					if (!wantExactLoginLax || corrExactLogin) && (!wantDateRank || corrDateRank == dynamicval.DateZoneRankKnownZone) && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(corrBest, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
						return false
					}
				}
			}

			// If Tier 2 already has a final literal winner at exact-login + known-zone rank 0,
			// skip Tier 2/3 work while scanning remaining chunks for Tier 1.
			if (!wantExactLoginLax || sameCallExactLogin) && (!wantDateRank || sameCallDateRank == dynamicval.DateZoneRankKnownZone) && (!redactOnGiant || sameCallSlots == 0) && giantFitFinal(sameCallBest, own, startupCutoff, maxBootEpoch, maxBootKnown) {
				return true
			}

			shortListed := sm
			if isJSON {
				bodyMatched, bErr := h.PerformBodyMatch(ctx, sm, input.body)
				if bErr != nil {
					streamErr = bErr
					return false
				}
				if len(bodyMatched) > 0 {
					sawBeforeStrict = true
				}
				if schemaNoiseStrict {
					bodyMatched = h.filterStrictNoiseMatches(bodyMatched, callBody.get(), userBodyNoise)
				}
				if len(bodyMatched) == 0 {
					return true
				}
				sawBodyMatched = true
				if totalBodyMatched == 0 {
					singleBodyBest = bodyMatched[0]
				}
				totalBodyMatched += len(bodyMatched)
				shortListed = bodyMatched
			} else if schemaNoiseStrict {
				var held []*models.Mock
				for _, m := range shortListed {
					if len(noiseEngine.PatternDrift(m, input.body, userBodyNoise)) == 0 {
						held = append(held, m)
					}
				}
				if len(held) == 0 {
					return true
				}
				shortListed = held
			}

			totalShortListed += len(shortListed)

			// Tier 2: sameCallBodies (first match across all chunks wins over any fuzzy,
			// while still letting a later pre-cutoff boot epoch or strictly fewer
			// redacted URL slots replace an earlier candidate).
			if sc := h.sameCallBodies(shortListed, callBody.get(), userBodyNoise); len(sc) > 0 {
				if wantDateRank || wantExactLoginLax {
					sc = orderLaxLoginBeforeDate(sc)
				}
				if redactOnGiant {
					scBest, scSlots := preferFewerRedactedURLFits(input, sc, urlRes)
					if sameCallSlots < 0 || scSlots < sameCallSlots {
						sameCallSlots = scSlots
						sameCallTier = append(sameCallTier[:0], scBest...)
						sameCallBest = nil
						sameCallExactLogin = false
						sameCallDateRank = uint8(dynamicval.DateZoneRankMismatch + 1)
					} else if scSlots == sameCallSlots {
						sameCallTier = append(sameCallTier, scBest...)
					} else {
						return true
					}
					if !maxBootKnown || maxBootEpoch > 0 {
						scBest = preferLatestStartupBoot(scBest, own, startupCutoff)
					}
					if wantDateRank || wantExactLoginLax {
						scBest = orderLaxLoginBeforeDate(scBest)
					}
					sExact := isLaxExactLogin(scBest[0])
					sRank := uint8(0)
					if wantDateRank {
						initLaxDateRank()
						sRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, scBest[0], laxDateStrictN, laxDateNow)
					}
					betterSC := sameCallBest == nil ||
						(wantExactLoginLax && sExact && !sameCallExactLogin) ||
						((!wantExactLoginLax || sExact == sameCallExactLogin) &&
							((wantDateRank && sRank < sameCallDateRank) ||
								((!wantDateRank || sRank == sameCallDateRank) && betterStartupBootCandidate(sameCallBest, scBest[0], own, startupCutoff))))
					if betterSC {
						sameCallBest = scBest[0]
						sameCallExactLogin = sExact
						sameCallDateRank = sRank
					}
					if (!wantExactLoginLax || sameCallExactLogin) && (!wantDateRank || sameCallDateRank == dynamicval.DateZoneRankKnownZone) && sameCallSlots == 0 && !wantCorr && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(sameCallBest, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
						return false
					}
					return true
				}
				sExact := isLaxExactLogin(sc[0])
				sRank := uint8(0)
				if wantDateRank {
					initLaxDateRank()
					sRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, sc[0], laxDateStrictN, laxDateNow)
				}
				betterSC := sameCallBest == nil ||
					(wantExactLoginLax && sExact && !sameCallExactLogin) ||
					((!wantExactLoginLax || sExact == sameCallExactLogin) &&
						((wantDateRank && sRank < sameCallDateRank) ||
							((!wantDateRank || sRank == sameCallDateRank) && betterStartupBootCandidate(sameCallBest, sc[0], own, startupCutoff))))
				if betterSC {
					sameCallBest = sc[0]
					sameCallExactLogin = sExact
					sameCallDateRank = sRank
				}
				if (!wantExactLoginLax || sameCallExactLogin) && (!wantDateRank || sameCallDateRank == dynamicval.DateZoneRankKnownZone) && !wantCorr && ((maxBootKnown && maxBootEpoch <= 0) || giantFitFinal(sameCallBest, own, startupCutoff, maxBootEpoch, maxBootKnown)) {
					return false
				}
				return true
			}

			// Tier 3: pairwise O(1)-RAM global best fuzzy match across all chunks.
			// Body similarity ALWAYS ranks before date-zone rank; date-zone rank
			// only breaks equal-similarity ties (both within a chunk and across
			// chunks), avoiding per-candidate strictDiff work on misses.
			fuzzyCands := shortListed
			if redactOnGiant {
				fzBest, fzSlots := preferFewerRedactedURLFits(input, shortListed, urlRes)
				if fuzzySlots < 0 || fzSlots < fuzzySlots {
					fuzzySlots = fzSlots
					fuzzyTier = append(fuzzyTier[:0], fzBest...)
					fuzzyBest = nil
					fuzzyExactLogin = false
					fuzzyScoreBest = fuzzyScore{}
					fuzzyDateRankKnown = false
					fuzzyDateRank = uint8(dynamicval.DateZoneRankMismatch + 1)
					fuzzyCands = fzBest
				} else if fzSlots == fuzzySlots {
					fuzzyTier = append(fuzzyTier, fzBest...)
					fuzzyCands = fzBest
				} else {
					return true
				}
			}
			if wantExactLoginLax && len(fuzzyCands) > 1 {
				if exactLoginF := filterExactLoginFits(fuzzyCands, liveHLax); len(exactLoginF) > 0 {
					fuzzyCands = exactLoginF
				}
			}
			okF, tiedBest, chunkScore, fErr := h.performFuzzyMatchWithTies(ctx, fuzzyCands, input.body)
			if fErr != nil {
				streamErr = fErr
				return false
			}
			if okF && len(tiedBest) > 0 {
				pickBestFuzzyTied := func(tied []*models.Mock) (best *models.Mock, bestRank uint8, rankKnown bool) {
					if len(tied) > 1 && (!maxBootKnown || maxBootEpoch > 0) {
						tied = preferLatestStartupBoot(tied, own, startupCutoff)
					}
					if wantExactLoginLax && len(tied) > 1 {
						if exactL := filterExactLoginFits(tied, liveHLax); len(exactL) > 0 {
							tied = exactL
						}
					}
					if len(tied) == 1 || !wantDateRank {
						return tied[0], 0, false
					}
					initLaxDateRank()
					best = tied[0]
					bestRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, best, laxDateStrictN, laxDateNow)
					if bestRank == dynamicval.DateZoneRankKnownZone {
						return best, bestRank, true
					}
					for _, cand := range tied[1:] {
						r := h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, cand, laxDateStrictN, laxDateNow)
						if r < bestRank {
							best = cand
							bestRank = r
							if bestRank == dynamicval.DateZoneRankKnownZone {
								break
							}
						}
					}
					return best, bestRank, true
				}
				chunkExact := isLaxExactLogin(tiedBest[0])
				if fuzzyBest == nil || (wantExactLoginLax && chunkExact && !fuzzyExactLogin) {
					cb, cr, ck := pickBestFuzzyTied(tiedBest)
					fuzzyBest = cb
					fuzzyExactLogin = chunkExact
					fuzzyScoreBest = chunkScore
					fuzzyDateRank = cr
					fuzzyDateRankKnown = ck
				} else if !wantExactLoginLax || chunkExact == fuzzyExactLogin {
					cmp := 0
					if fuzzyScoreBest.kind == chunkScore.kind {
						cmp = compareFuzzyScore(chunkScore, fuzzyScoreBest)
					} else {
						// Mixed scoring metric across chunks (e.g. one chunk exceeded
						// Levenshtein budget): score the pair together on one metric.
						okCmp, pairTied, pairScore, cErr := h.performFuzzyMatchWithTies(ctx, []*models.Mock{fuzzyBest, tiedBest[0]}, input.body)
						if cErr != nil {
							streamErr = cErr
							return false
						}
						if okCmp && len(pairTied) == 1 {
							if pairTied[0] == tiedBest[0] {
								cmp = 1
								chunkScore = pairScore
							} else {
								cmp = -1
								fuzzyScoreBest = pairScore
							}
						}
					}
					if cmp > 0 {
						cb, cr, ck := pickBestFuzzyTied(tiedBest)
						fuzzyBest = cb
						fuzzyExactLogin = chunkExact
						fuzzyScoreBest = chunkScore
						fuzzyDateRank = cr
						fuzzyDateRankKnown = ck
					} else if cmp == 0 {
						// Equal similarity across chunks: break ties by date-zone
						// rank (known zone first), then startup boot order. If the
						// current winner is already known-zone rank 0 and no later
						// candidate has a better startup boot epoch, skip ranking
						// the tied chunk completely.
						if wantDateRank && !fuzzyDateRankKnown {
							initLaxDateRank()
							fuzzyDateRank = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, fuzzyBest, laxDateStrictN, laxDateNow)
							fuzzyDateRankKnown = true
						}
						canBeatByBoot := false
						if !maxBootKnown || maxBootEpoch > 0 {
							for _, cand := range tiedBest {
								if betterStartupBootCandidate(fuzzyBest, cand, own, startupCutoff) {
									canBeatByBoot = true
									break
								}
							}
						}
						if (wantDateRank && fuzzyDateRank > dynamicval.DateZoneRankKnownZone) || canBeatByBoot {
							cb, cr, ck := pickBestFuzzyTied(tiedBest)
							replace := false
							if wantDateRank {
								if !ck {
									initLaxDateRank()
									cr = h.httpMockDateZoneRank(ctx, mockDb, input, liveDestGiant, cb, laxDateStrictN, laxDateNow)
								}
								if cr < fuzzyDateRank {
									replace = true
									fuzzyDateRank = cr
									fuzzyDateRankKnown = true
								} else if cr == fuzzyDateRank && betterStartupBootCandidate(fuzzyBest, cb, own, startupCutoff) {
									replace = true
								}
							} else if betterStartupBootCandidate(fuzzyBest, cb, own, startupCutoff) {
								replace = true
							}
							if replace {
								fuzzyBest = cb
								fuzzyExactLogin = chunkExact
								fuzzyScoreBest = chunkScore
							}
						}
					}
				}
			}
			return true
		}
		if len(preloadedNarrow) > 0 {
			visitLaxChunk(preloadedNarrow)
		} else if sErr := mergeHTTPGiantChunksCtx(ctx, mockDb, perTestMocks, streamKeys, exactGiantChunkSize, visitLaxChunk); sErr != nil {
			return false, nil, nil, false, sErr
		}
		if streamErr != nil {
			return false, nil, nil, false, streamErr
		}

		// Resolve winner strictly by tier priority: Tier 1 > Tier 2 / SingleBody > Tier 3.
		if corrBest != nil {
			if corrSlots > 0 {
				corrTier = preferLatestStartupBoot(corrTier, own, startupCutoff)
				if ambiguousRedactedURLFits(input, corrTier, urlRes, corrSlots) {
					return false, nil, nil, false, errAmbiguousRedactedURL
				}
			}
			sv, claimed, cErr := h.claim(ctx, corrBest, mockDb, nil, corrBindings)
			if cErr != nil {
				return false, nil, nil, false, cErr
			}
			if !claimed {
				return false, nil, nil, true, nil
			}
			recordServedAbsentExcusedForHTTP(ctx, mockDb, corrBest, input, headerNoise, false)
			noteServedAs(how, dynID, false)
			return true, sv, nil, false, nil
		}
		if sameCallSlots > 0 {
			sameCallTier = preferLatestStartupBoot(sameCallTier, own, startupCutoff)
			if ambiguousRedactedURLFits(input, sameCallTier, urlRes, sameCallSlots) {
				return false, nil, nil, false, errAmbiguousRedactedURL
			}
		}
		if sameCallBest == nil && fuzzySlots > 0 {
			fuzzyTier = preferLatestStartupBoot(fuzzyTier, own, startupCutoff)
			if ambiguousRedactedURLFits(input, fuzzyTier, urlRes, fuzzySlots) {
				return false, nil, nil, false, errAmbiguousRedactedURL
			}
		}
		if isJSON && totalBodyMatched == 1 && singleBodyBest != nil {
			detected, _ := noiseEngine.Detect(singleBodyBest, input.body, userBodyNoise)
			if hasExcusedAbsentHeaderNamesForHTTP(ctx, mockDb, singleBodyBest, input, headerNoise) {
				detected = nil
			}
			sv, claimed, cErr := h.claim(ctx, singleBodyBest, mockDb, detected, nil)
			if cErr != nil {
				return false, nil, nil, false, cErr
			}
			if !claimed {
				return false, nil, nil, true, nil
			}
			recordServedAbsentExcusedForHTTP(ctx, mockDb, singleBodyBest, input, headerNoise, false)
			noteServedAs(how, dynID, false)
			h.noteFieldsOnOneSide(how, singleBodyBest, callBody.get(), userBodyNoise)
			return true, sv, nil, false, nil
		}
		var bestMatch *models.Mock
		isClosestGuess := false
		if sameCallBest != nil {
			bestMatch = sameCallBest
		} else if fuzzyBest != nil {
			bestMatch = fuzzyBest
			isClosestGuess = totalShortListed > 1
		}
		if bestMatch != nil {
			detected, _ := noiseEngine.Detect(bestMatch, input.body, userBodyNoise)
			if hasExcusedAbsentHeaderNamesForHTTP(ctx, mockDb, bestMatch, input, headerNoise) {
				detected = nil
			}
			sv, claimed, cErr := h.claim(ctx, bestMatch, mockDb, detected, nil)
			if cErr != nil {
				return false, nil, nil, false, cErr
			}
			if !claimed {
				return false, nil, nil, true, nil
			}
			recordServedAbsentExcusedForHTTP(ctx, mockDb, bestMatch, input, headerNoise, false)
			noteServedAs(how, dynID, isClosestGuess)
			if how != nil && how.answer == models.AnswerClosestBody {
				how.fields = h.bodyFieldsDiffering(bestMatch, callBody.get(), userBodyNoise)
			}
			h.noteFieldsOnOneSide(how, bestMatch, callBody.get(), userBodyNoise)
			return true, sv, nil, false, nil
		}
		phase := models.MatchPhaseExhausted
		keptOnly := false
		switch {
		case !sawSchema:
			phase = models.MatchPhaseSchema
		case !sawAfterKept:
			phase = models.MatchPhaseSchema
			keptOnly = true
		case isJSON && !sawBodyMatched:
			if sawBeforeStrict {
				phase = models.MatchPhaseStrict
			} else {
				phase = models.MatchPhaseBody
			}
		case !isJSON && schemaNoiseStrict && totalShortListed == 0:
			phase = models.MatchPhaseStrict
		}
		return false, nil, &matchDiag{phase: phase, keptOnly: keptOnly, candidates: len(comparedPool), pool: comparedPool}, false, nil
	}

	runGiantStream := func(streamKeys []string, dynID bool) (matched bool, served *models.Mock, d *matchDiag, retry bool, err error) {
		var (
			emptyKey   httpEmptyCohortKey
			emptyC     *httpRefusalCache
			trackEmpty bool
		)
		if outsideCallGiant && hasOutsideGuardPhaseInfo(mockDb) && len(streamKeys) == 1 &&
			!envrewrite.Active(ctx) && len(urlNoise) == 0 && len(userBodyNoise) == 0 && !redactOnGiant {
			emptyKey, emptyC, trackEmpty = httpEmptyCohortKeyFor(mockDb, streamKeys[0], input.method, liveDestGiant, openOnly, narrowWriteGiant, dynID)
			if trackEmpty && emptyC.isCohortOutsideEmpty(emptyKey) {
				return false, nil, &matchDiag{phase: models.MatchPhaseSchema, candidates: len(comparedPool), pool: comparedPool}, false, nil
			}
		}
		// When !dynID, len(perTestMocks) == 0, and tryBodyWinKeyFast already
		// checked 100% of exact-body recordings (bodyWinKey resident, !bodyGiant,
		// no noise/redaction in the cohort), streamExactBody over 30k off-heap
		// mocks can never find an exact-body match -- run streamLax directly.
		skipExactBodyPass := false
		if !dynID && !hasAnyHTTPMockMatchingMethodPath(perTestMocks, own, input.method, input.url.Path) &&
			httpGiantPlainWriteBodyAbsentInHomogeneousCohort(ctx, mockDb, input, coarseWinKey, urlNoise, len(userBodyNoise) == 0) {
			skipExactBodyPass = true
		} else if !dynID && len(perTestMocks) == 0 && bodyWinKey != "" && !bodyGiant && len(input.body) > 0 && len(input.body) <= httpWindowMaxBodyKeyBytes &&
			len(userBodyNoise) == 0 && !envrewrite.Active(ctx) && !redactOnGiant {
			if em := httpCohortMetaOf(mockDb, coarseWinKey); em != nil && (em.flags&httpCohortHasNoiseOrRedacted) == 0 {
				skipExactBodyPass = true
			}
		}
		// Narrow field-key fast probe for giant JSON cohorts at app start (e.g.
		// 3,300+ start recordings sharing one route where request_id changes and
		// customer stays recorded): probe ALL indexed live scalar field keys
		// against compactKeyIndex (0 disk reads), pick the narrowest key in
		// [1..64], load its candidates ONCE, and proceed ONLY when EVERY
		// candidate on exactWinKey passes plan.matches (no colliding entity, no
		// uncovered array/depth>2/short-or-long/bool/null/date difference). If
		// any candidate fails plan.matches, abort narrow completely and fall
		// through to the unmodified full/ShapeBucketIndex path. Always pass
		// streamKeys (not narrowKeys) to MaxStartupBootEpochOf.
		if ctx.Value(httpNarrowAbortedKey{}) == nil &&
			!dynID && !openOnly && len(streamKeys) == 1 && streamKeys[0] == exactWinKey &&
			len(input.body) > 0 && len(userBodyNoise) == 0 && !envrewrite.Active(ctx) && !redactOnGiant {
			var (
				narrowKeys  []string
				narrowCands []*models.Mock
			)
			if pre, okPre := ctx.Value(httpPreloadedNarrowKey{}).(*httpPreloadedNarrow); okPre && pre != nil && len(pre.cands) > 0 {
				narrowKeys = pre.narrowKeys
				narrowCands = pre.cands
			} else if bf, okBF := mockDb.(integrations.BeforeFirstTestChecker); okBF && bf.BeforeFirstTest() {
				if narrowPlan := httpBuildNarrowPlan(mockDb, exactWinKey, input.body); narrowPlan != nil {
					if nKeys, cands, okAll := loadVerifiedHTTPNarrowCands(ctx, mockDb, perTestMocks, input, narrowPlan); okAll {
						narrowKeys = nKeys
						narrowCands = cands
					}
				}
			}
			if len(narrowCands) > 0 {
				if hostScopedGiant {
					if !skipExactBodyPass {
						if okM, sv, d1, rt, _, eErr := streamExactBody(narrowKeys, false, true, nil, nil, narrowCands, streamKeys); eErr != nil || rt || okM {
							return okM, sv, d1, rt, eErr
						}
					}
					if okM, sv, d2, rt, lErr := streamLax(narrowKeys, false, true, nil, nil, narrowCands, streamKeys); lErr != nil || rt || okM {
						return okM, sv, d2, rt, lErr
					}
				} else {
					if !skipExactBodyPass {
						if okM, sv, d1, rt, _, eErr := streamExactBody(narrowKeys, false, false, nil, nil, narrowCands, streamKeys); eErr != nil || rt || okM {
							return okM, sv, d1, rt, eErr
						}
					}
					if okM, sv, d2, rt, lErr := streamLax(narrowKeys, false, false, nil, nil, narrowCands, streamKeys); lErr != nil || rt || okM {
						return okM, sv, d2, rt, lErr
					}
				}
			}
		}
		sawAnyEligible := false
		var eligiblePtr *bool
		if trackEmpty {
			eligiblePtr = &sawAnyEligible
		}
		if hostScopedGiant {
			sawOther := false
			sawSchema := true
			var d1 *matchDiag
			if !skipExactBodyPass {
				var (
					okM  bool
					sv   *models.Mock
					rt   bool
					eErr error
				)
				okM, sv, d1, rt, sawSchema, eErr = streamExactBody(streamKeys, dynID, true, &sawOther, eligiblePtr, nil, nil)
				if eErr != nil || rt || okM || (d1 != nil && d1.phase == models.MatchPhaseExhausted) {
					return okM, sv, d1, rt, eErr
				}
			}
			var d2 *matchDiag
			if sawSchema {
				var (
					okM  bool
					sv   *models.Mock
					rt   bool
					lErr error
				)
				okM, sv, d2, rt, lErr = streamLax(streamKeys, dynID, true, &sawOther, eligiblePtr, nil, nil)
				if lErr != nil || rt || okM {
					return okM, sv, d2, rt, lErr
				}
			}
			if !sawOther {
				if trackEmpty && !sawAnyEligible && (d2 == nil || !d2.outsidePauseRefused) {
					emptyC.markCohortOutsideEmpty(emptyKey)
				}
				if d2 != nil {
					return false, nil, d2, false, nil
				}
				if d1 != nil {
					return false, nil, d1, false, nil
				}
				return false, nil, &matchDiag{phase: models.MatchPhaseSchema, candidates: len(comparedPool), pool: comparedPool}, false, nil
			}
		}
		sawSchema := true
		var d1 *matchDiag
		if !skipExactBodyPass {
			var (
				okM  bool
				sv   *models.Mock
				rt   bool
				eErr error
			)
			okM, sv, d1, rt, sawSchema, eErr = streamExactBody(streamKeys, dynID, false, nil, eligiblePtr, nil, nil)
			if eErr != nil || rt || okM || (d1 != nil && d1.phase == models.MatchPhaseExhausted) {
				return okM, sv, d1, rt, eErr
			}
		}
		var d2 *matchDiag
		if sawSchema {
			var (
				okM  bool
				sv   *models.Mock
				rt   bool
				lErr error
			)
			okM, sv, d2, rt, lErr = streamLax(streamKeys, dynID, false, nil, eligiblePtr, nil, nil)
			if lErr != nil || rt || okM {
				return okM, sv, d2, rt, lErr
			}
		}
		if trackEmpty && !sawAnyEligible && (d2 == nil || !d2.outsidePauseRefused) {
			emptyC.markCohortOutsideEmpty(emptyKey)
		}
		if d2 != nil {
			return false, nil, d2, false, nil
		}
		if d1 != nil {
			return false, nil, d1, false, nil
		}
		return false, nil, &matchDiag{phase: models.MatchPhaseSchema, candidates: len(comparedPool), pool: comparedPool}, false, nil
	}

	tryBodyWinKeyFast := func(sameHostOnly bool, sawOtherHost *bool) (matched bool, served *models.Mock, diag *matchDiag, retry bool, err error) {
		if bodyWinKey == "" || bodyGiant || len(userBodyNoise) != 0 || len(unfilteredMocks) == 0 {
			return false, nil, nil, false, nil
		}
		maxEpFast, maxEpKnownFast := integrations.MaxStartupBootEpochOf(mockDb, integrations.StartupCutoffOf(mockDb), models.HTTP, exactWinKey)
		if !maxEpKnownFast {
			return false, nil, nil, false, nil
		}
		resCh := filterChunk(unfilteredMocks, sameHostOnly, sawOtherHost)
		if len(resCh) == 0 {
			return false, nil, nil, false, nil
		}
		resSM, sErr := h.SchemaMatch(ctx, input, resCh, headerNoise, urlNoise, false)
		if sErr != nil {
			return false, nil, nil, false, sErr
		}
		if len(resSM) == 0 {
			return false, nil, nil, false, nil
		}
		// Only exact literal bodies settle on bodyWinKey; masked-body
		// recordings whose EffectiveBody() differs from input.body fall
		// through to streamExactBody([]string{exactWinKey}, false) so
		// off-heap stateful cursors advance cleanly.
		var (
			urlRes      []*regexp.Regexp
			urlResBuilt bool
			redactOn    = redactOnGiant
			litSM       = make([]*models.Mock, 0, len(resSM))
		)
		for _, m := range resSM {
			if m == nil || m.Spec.HTTPReq == nil {
				continue
			}
			if len(m.Spec.HTTPReq.Body) != len(input.body) || m.Spec.HTTPReq.Body != string(input.body) {
				continue
			}
			if redactOn && len(m.Noise) > 0 {
				if !urlResBuilt {
					urlRes, urlResBuilt = compileURLNoise(h.Logger, urlNoise), true
				}
				if httpURLRedactedSlots(input, m, urlRes) > 0 {
					continue
				}
			}
			litSM = append(litSM, m)
		}
		resSM = litSM
		if len(resSM) == 0 {
			return false, nil, nil, false, nil
		}
		startupCutoff := integrations.StartupCutoffOf(mockDb)
		maxBootEpoch, maxBootKnown := integrations.MaxStartupBootEpochOf(mockDb, startupCutoff, models.HTTP, bodyWinKey)
		if !maxBootKnown || maxBootEpoch > 0 {
			resSM = preferLatestStartupBoot(resSM, own, startupCutoff)
		}
		heldFn := func(m *models.Mock) bool {
			return len(noiseEngine.PatternDrift(m, input.body, userBodyNoise)) == 0
		}
		okB, cand := h.exactBodyMatch(input.body, resSM, heldFn)
		if !okB || cand == nil {
			return false, nil, nil, false, nil
		}
		if maxEpFast > 0 && (!statefulMocks || cand.TestModeInfo.Consume != models.ConsumeCursorSaturate) {
			return false, nil, nil, false, nil
		}
		var (
			commitCursor func()
			answered     *answeredSequence
		)
		if statefulMocks && cand.TestModeInfo.Consume == models.ConsumeCursorSaturate && cand.Spec.HTTPReq != nil {
			var cErr error
			cand, commitCursor, answered, cErr = h.resolveGiantLaxCursor(ctx, input, cand, perTestMocks, []string{bodyWinKey}, func(raw []*models.Mock) []*models.Mock {
				return filterChunk(raw, sameHostOnly, nil)
			}, own, mockDb, headerNoise, urlNoise, false)
			if cErr != nil {
				return false, nil, nil, false, cErr
			}
			if answered != nil {
				return false, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, answered: answered}, false, nil
			}
		}
		sv, claimed, cErr := h.claim(context.WithValue(ctx, keepForRepeatsKey{}, true), cand, mockDb, nil, nil)
		if cErr != nil {
			return false, nil, nil, false, cErr
		}
		if !claimed {
			return false, nil, nil, true, nil
		}
		if sv != nil {
			recordServedAbsentExcusedForHTTP(ctx, mockDb, cand, input, headerNoise, false)
			if commitCursor != nil {
				commitCursor()
			}
			noteServedAs(how, false, false)
			return true, sv, nil, false, nil
		}
		return false, nil, nil, false, nil
	}

	var lastDiag *matchDiag
	if !exactGiant {
		// Failure Mode A: exact pathKey cohort is <=4096 (100% resident).
		// Run exact-URL passes on resident real mockDb FIRST so an exact
		// path match ALWAYS wins over a coarse dynamic-ID match.
		if len(unfilteredMocks) > 0 {
			if hostScopedGiant {
				sameHost, otherHost := partitionByDest(unfilteredMocks, liveDestGiant)
				if len(sameHost) > 0 && len(otherHost) > 0 {
					sameExact := laxRead{pass1: sameHost, compared: sameHost}
					okS, svS, _, rtS, lErrS := h.laxPasses(ctx, how, input, mockDb, sameExact, own, &localEndTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, false, schemaNoiseStrict, statefulMocks, mockCorrelation)
					if lErrS != nil {
						return ctx, localEndTurn, false, nil, nil, false, false, lErrS
					}
					if rtS {
						return ctx, localEndTurn, false, nil, nil, true, false, nil
					}
					if okS {
						return ctx, localEndTurn, true, svS, nil, false, false, nil
					}
				}
			}
			wholeExact := laxRead{pass1: unfilteredMocks, compared: comparedPool}
			okM, sv, d, rt, lErr := h.laxPasses(ctx, how, input, mockDb, wholeExact, own, &localEndTurn, noiseEngine, headerNoise, userBodyNoise, urlNoise, false, schemaNoiseStrict, statefulMocks, mockCorrelation)
			if lErr != nil {
				return ctx, localEndTurn, false, nil, nil, false, false, lErr
			}
			if rt {
				return ctx, localEndTurn, false, nil, nil, true, false, nil
			}
			if okM {
				return ctx, localEndTurn, true, sv, nil, false, false, nil
			}
			lastDiag = d
		}
	} else {
		// Failure Mode B: exact pathKey cohort is >4096. When the exact
		// (method, path, body) cohort is <=4096 (!bodyGiant, 100% resident
		// after EnsureWindowCohort) and no user body noise applies, try
		// exact-URL + exact-body over the resident pool FIRST (same-host
		// first when outside a test) so giant POST cohorts settle in O(1)
		// without streaming all recordings from disk.
		if hostScopedGiant {
			sawOther := false
			okB, svB, dB, rtB, bErr := tryBodyWinKeyFast(true, &sawOther)
			if bErr != nil {
				return ctx, localEndTurn, false, nil, nil, false, false, bErr
			}
			if rtB {
				return ctx, localEndTurn, false, nil, nil, true, false, nil
			}
			if okB {
				return ctx, localEndTurn, true, svB, nil, false, false, nil
			}
			if dB != nil && dB.phase == models.MatchPhaseExhausted {
				return ctx, localEndTurn, false, nil, dB, false, false, nil
			}
			if sawOther {
				okB, svB, dB, rtB, bErr = tryBodyWinKeyFast(false, nil)
				if bErr != nil {
					return ctx, localEndTurn, false, nil, nil, false, false, bErr
				}
				if rtB {
					return ctx, localEndTurn, false, nil, nil, true, false, nil
				}
				if okB {
					return ctx, localEndTurn, true, svB, nil, false, false, nil
				}
				if dB != nil && dB.phase == models.MatchPhaseExhausted {
					return ctx, localEndTurn, false, nil, dB, false, false, nil
				}
			}
		} else {
			okB, svB, dB, rtB, bErr := tryBodyWinKeyFast(false, nil)
			if bErr != nil {
				return ctx, localEndTurn, false, nil, nil, false, false, bErr
			}
			if rtB {
				return ctx, localEndTurn, false, nil, nil, true, false, nil
			}
			if okB {
				return ctx, localEndTurn, true, svB, nil, false, false, nil
			}
			if dB != nil && dB.phase == models.MatchPhaseExhausted {
				return ctx, localEndTurn, false, nil, dB, false, false, nil
			}
		}
		// Run exact-URL + exact-body across ALL canonical chunks BEFORE any
		// lax fallback. streamLax uses strict SchemaMatch directly and
		// intentionally stays fail-closed without Pass-1 absent-header fallback.
		okM, sv, d, rt, sErr := runGiantStream([]string{exactWinKey}, false)
		if sErr != nil {
			return ctx, localEndTurn, false, nil, nil, false, false, sErr
		}
		if rt {
			return ctx, localEndTurn, false, nil, nil, true, false, nil
		}
		if okM {
			return ctx, localEndTurn, true, sv, nil, false, false, nil
		}
		if d != nil && d.phase == models.MatchPhaseExhausted {
			return ctx, localEndTurn, false, nil, d, false, false, nil
		}
		if d != nil {
			lastDiag = d
		}
	}
	// Coarse dynamic-ID fallback ONLY after exact-URL found zero schema
	// matches (matching laxPasses: never fall back after kept-for-repeats,
	// body_mismatch, strict_noise_reject, or exhausted).
	// When outside a test in exact mode with !exactGiant (all exact-path
	// recordings were already resident and missed) and a giant coarse cohort
	// (>4,096 different-path recordings), skip streaming the coarse cohort
	// whenever the read provably cannot match any different-path recording
	// (0 off-heap disk decodes, <1 ms refusal).
	skipCoarseGiantOutside := outsideCallGiant && !exactGiant && coarseGiant &&
		outsideReadCannotMatchDifferentPath(ctx, mockDb, input, urlNoise)
	if !skipCoarseGiantOutside && autoURLDynamic && coarseWinKey != "" && (coarseGiant || exactGiant) &&
		(lastDiag == nil || (lastDiag.phase == models.MatchPhaseSchema && !lastDiag.keptOnly)) {
		okM, sv, d, rt, sErr := runGiantStream([]string{coarseWinKey}, true)
		if sErr != nil {
			return ctx, localEndTurn, false, nil, nil, false, false, sErr
		}
		if rt {
			return ctx, localEndTurn, false, nil, nil, true, false, nil
		}
		if okM {
			return ctx, localEndTurn, true, sv, nil, false, false, nil
		}
		if d != nil && d.phase == models.MatchPhaseExhausted {
			return ctx, localEndTurn, false, nil, d, false, false, nil
		}
		if d != nil {
			lastDiag = d
		}
	}
	if lastDiag == nil {
		lastDiag = &matchDiag{phase: models.MatchPhaseSchema, candidates: len(comparedPool), pool: comparedPool}
	}
	return ctx, localEndTurn, false, nil, lastDiag, false, true, nil
}

// laxRead is what the passes of a call with the proven switch off read
// (laxPasses): the recordings the first pass compares, those the second
// compares (when nil, pass1 is reused with no closure allocation), and the
// miss a pass reports, completed with the pool the call was compared against
// (when missed is nil, compared is used directly).
type laxRead struct {
	pass1              []*models.Mock
	compared           []*models.Mock
	pass2              func() ([]*models.Mock, error)
	missed             func(*matchDiag) (*matchDiag, error)
	holdRearm          bool
	absentFallbackOnly bool
	outsidePool        *outsidePoolEntry
}

// canRunAbsentHeaderFallback reports whether decodeHTTP's last-resort Pass-1
// absent-header-key fallback may run after all strict passes (primary exact,
// dynamic-ID, env-rewrite, S12 background, AnswerRepeatRead, tryReadThrough,
// and open-at-stop) missed with zero strict schema survivors.
func canRunAbsentHeaderFallback(diag *matchDiag, mockDb integrations.MockMemDb) bool {
	return canRunAbsentHeaderFallbackCtx(context.Background(), diag, mockDb)
}

func canRunAbsentHeaderFallbackCtx(ctx context.Context, diag *matchDiag, mockDb integrations.MockMemDb) bool {
	if provenswitch.On() || !integrations.TolerateAbsentHeaderKeysFor(mockDb) {
		return false
	}
	if diag == nil {
		return true
	}
	if diag.keptOnly || diag.answered != nil || diag.variable != nil || diag.strictSchemaCandidate {
		return false
	}
	if diag.phase == models.MatchPhaseSchema {
		return true
	}
	// Under ExactMatching(), strictServe skips the lax SchemaMatch pass so
	// same-route header misses surface as MatchPhaseStrict. matchCascade sets
	// diag.strictSchemaCandidate whenever >=1 recording in diag.pool satisfies
	// strict SchemaMatch (or on exactGiant cohorts), keeping the released version's exact
	// invariant: fallback runs iff zero strict schema candidates existed.
	return exactMatchingForCtx(ctx, mockDb) && diag.phase == models.MatchPhaseStrict
}

// miss is laxPasses' answer for a call no recording answers: d, completed.
func (rd laxRead) miss(d *matchDiag) (bool, *models.Mock, *matchDiag, bool, error) {
	if rd.missed == nil {
		d.candidates, d.pool = len(rd.compared), rd.compared
		return false, nil, d, false, nil
	}
	d, err := rd.missed(d)
	if err != nil {
		return false, nil, nil, false, err
	}
	return false, nil, d, false, nil
}

// laxPasses are matchCascade's passes with the proven switch off, over the
// recordings rd reads: the schema match (exact path or url noise, then
// auto-detected id segments), the exact body, the correlation, the body
// schema and the fuzzy match. retry: a claim was lost to another call,
// which then reads the store again. endTurn holds the call's turn (admit),
// taken here when the call holds none. how notes when a call is served with
// another call's recording (noteServedAs, reportServedAnother).
func (h *HTTP) laxPasses(ctx context.Context, how *servedAs, input *req, mockDb integrations.MockMemDb, rd laxRead, own func(*models.Mock) bool, endTurn *func(), noiseEngine *mocknoise.Engine, headerNoise map[string][]string, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, schemaNoiseStrict bool, statefulMocks bool, mockCorrelation bool) (bool, *models.Mock, *matchDiag, bool, error) {
	if *endTurn == nil {
		turn, end, err := admit(ctx, input.client, int64(len(input.body))+recordedBytes(rd.pass1, models.Method(input.method)))
		*endTurn = end
		if err != nil {
			return false, nil, nil, false, err
		}
		ctx = turn
	}

	// The call's body, read once for this match, the first time a check
	// reads it (callBodyRead): every check below that compares it with
	// recordings (filterStrictNoiseMatches, noteFieldsOnOneSide,
	// sameCallBodies, bodyFieldsDiffering) reads this one, and a call
	// served before any of them makes none.
	callBody := callBodyRead{raw: input.body}

	// Matching process
	var schemaMatched []*models.Mock
	var err error
	idVaried := false
	callReadMemo := newOutsideReadPoolMemo(ctx)
	if !rd.absentFallbackOnly {
		// Pass 1: exact URL + configured url-noise only. Deterministic and
		// genuinely-distinct calls match here and are never relaxed.
		schemaMatched, err = h.SchemaMatch(ctx, input, rd.pass1, headerNoise, urlNoise, false)
		if err != nil {
			return false, nil, nil, false, err
		}
		// Pass 2 (zero-config DEFAULT): only when nothing matched the URL exactly
		// or under url-noise, retry allowing auto-detected dynamic id segments
		// (numeric/uuid/hex/long token) to vary — so a non-deterministic path id
		// doesn't 502 with no config. Disable via OutgoingOptions.DisableAutoURLDynamic.
		// A recording this pass finds is of another path: the call is
		// served with it, and reported as answered with another call's
		// recording (noteServedAs, reportServedAnother), never as its own.
		if len(schemaMatched) == 0 && autoURLDynamic {
			if outsideCall, _ := outsideTestPinned(ctx); outsideCall {
				liveDest := liveDestination(ctx, input)
				if diskHit, diskErr := h.tryFindExactAppStartDiskMock(ctx, mockDb, input, liveDest, headerNoise); diskErr != nil {
					if h.Logger != nil {
						h.Logger.Debug("app-start exact disk lookup fell through on error", zap.Error(diskErr))
					}
				} else if diskHit != nil {
					noteServedAs(how, false, false)
					return true, diskHit, nil, false, nil
				}
			}
			pass2 := rd.pass1
			if rd.pass2 != nil {
				pass2, err = rd.pass2()
				if err != nil {
					return false, nil, nil, false, err
				}
			}
			outsideCallP2, _ := outsideTestPinned(ctx)
			if outsideCallP2 && len(pass2) > 1 && outsideReadCannotMatchDifferentPath(ctx, mockDb, input, urlNoise) && !distinctRecordedPathsAtMostOne(pass2) {
				schemaMatched = nil
			} else {
				schemaMatched, err = h.SchemaMatch(ctx, input, pass2, headerNoise, urlNoise, true)
				if err != nil {
					return false, nil, nil, false, err
				}
			}
			if len(schemaMatched) > 0 {
				outsideCall, _ := outsideTestPinned(ctx)
				liveDest := liveDestination(ctx, input)
				if outsideCall && !exactMatchingForCtx(ctx, mockDb) && !integrations.ExactServing(mockDb) {
					if exactInSet, exactMock := findExactHTTPMatchInRecordedSet(mockDb, input, liveDest); exactInSet {
						if exactMock != nil && !integrations.IsAppStartHidden(mockDb, exactMock) && isHTTPOutsideSafeExactMock(mockDb, exactMock) {
							// Serve exactMock as a non-consuming copy directly:
							// it may be an already-served per-test recording
							// outside the between-tests view, so passing it
							// through h.claim would retry in a tight loop.
							served, respErr := withResponse(exactMock)
							if respErr != nil {
								return false, nil, nil, false, respErr
							}
							if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
								_ = dbUsed.MarkMockAsUsed(*exactMock)
							}
							noteServedAs(how, false, false)
							return true, served, nil, false, nil
						}
						schemaMatched = nil
					}
				}
				if len(schemaMatched) > 0 {
					strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
					servedTracker := servedInReplayFor(mockDb)
					oneLoginTr := h.oneLoginCITrackerFor(mockDb)
					inGap := outsideCall && isOutsideCallInGap(mockDb)
					solePathValue := !outsideCall || distinctRecordedPathsAtMostOne(schemaMatched)
					exactOrServing := !outsideCall && (exactMatchingForCtx(ctx, mockDb) || integrations.ExactServing(mockDb))
					inOpenOutsideWritePass1 := exactOrServing && !exactMatchingForCtx(ctx, mockDb) && isNarrowOutsideHTTPWrite(input) && hasOutsideGuardPhaseInfo(mockDb) && allHTTPMocksOutsideEveryTest(mockDb, own, schemaMatched)
					filtered := make([]*models.Mock, 0, len(schemaMatched))
					for _, m := range schemaMatched {
						if m == nil {
							continue
						}
						if !mockMatchesExactPathAndQuery(input, m) {
							var appOrClock, hasAppOrClock bool
							if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) {
								appOrClock = h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, m, strictN, false)
								hasAppOrClock = true
								verdict := dynamicval.VerdictUnclear
								if appOrClock {
									verdict = dynamicval.VerdictAppMinted
								}
								if integrations.BorrowedByChangedCall(mockDb, m.Name, verdict) {
									continue
								}
							}
							if (outsideCall || isTrackerAheadStore(mockDb)) && hasOutsideGuardPhaseInfo(mockDb) {
								if isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m) {
									if !h.outsideDiffsAllowedForReadInGapWithMemoOpt(ctx, mockDb, input, liveDest, m, strictN, schemaMatched, callReadMemo, solePathValue) {
										continue
									}
								} else if isNarrowOutsideHTTPWrite(input) && !exactMatchingForCtx(ctx, mockDb) {
									// Let filterOutsideChangedWriteCandidatesWithPause ->
									// DecideOutsideChangedCall decide path-changed writes
									// (e.g. single unused POST /orders/9 vs /orders/7).
								} else if !solePathValue && !isHTTPDataFreeWrite(input, m) {
									if !h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, m, strictN, inGap) {
										continue
									}
								} else if !h.allowOutsideChangedValueForMockPrechecked(ctx, mockDb, input, liveDest, m, strictN, servedTracker, oneLoginTr, inGap, true, appOrClock, hasAppOrClock, callReadMemo) {
									continue
								}
							} else if exactOrServing && !inOpenOutsideWritePass1 {
								if own != nil && own(m) && !integrations.IsOutsideEveryTestRecording(mockDb, m) {
									recPath, _ := recordedStrictURL(m)
									if recPath != input.url.Path && httpOwnCoarsePathCouldMatch(recPath, input.url.Path) {
										filtered = append(filtered, m)
										continue
									}
								}
								clockOnly := !isHTTPDataFreeWrite(input, m)
								allowed := false
								if hasAppOrClock && !clockOnly {
									allowed = appOrClock
								} else if !hasAppOrClock || appOrClock {
									allowed = h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, m, strictN, clockOnly)
								}
								if !allowed && !allowHTTPOutsideRecordingChangedValue(mockDb, input, m) {
									continue
								}
							}
						}
						filtered = append(filtered, m)
					}
					schemaMatched = filtered
				}
			}
			if len(schemaMatched) > 0 {
				idVaried = true
				if ce := h.Logger.Check(zap.DebugLevel, "http url: matched via auto-detected dynamic path segment(s) after no exact/url-noise match"); ce != nil {
					ce.Write(zap.Int("candidates", len(schemaMatched)))
				}
			}
		}
	}

	// Pass 3 (Pass-1 guarded absent-header-key fallback, OFF by default):
	// runs ONLY when explicitly requested via absentFallbackOnly (from
	// decodeHTTP after every strict pass, tryReadThrough, and open-at-stop
	// missed with zero strict schema survivors), KEPLOY_PROVEN is off, and the
	// open test opted into TolerateAbsentHeaderKeys. Re-runs SchemaMatch with
	// absent non-protected, non-discriminator header keys excused over ONLY
	// the per-test pool plus explicitly named Mapping.Worker/Startup mocks
	// (never autoURLDynamic, never fuzzy Levenshtein-body selection).
	headerTolerated := false
	var toleratedKeys []string
	if rd.absentFallbackOnly && !provenswitch.On() && integrations.TolerateAbsentHeaderKeysFor(mockDb) {
		schemaMatched, toleratedKeys, err = h.schemaMatchTolerateAbsentHeadersWithBody(ctx, input, rd.pass1, own, mockDb, headerNoise, userBodyNoise, urlNoise)
		if err != nil {
			return false, nil, nil, false, err
		}
		if len(schemaMatched) > 0 {
			headerTolerated = true
		}
	}

	if len(schemaMatched) == 0 {
		if outsideCall, _ := outsideTestPinned(ctx); outsideCall && isNarrowOutsideHTTPWrite(input) && !exactMatchingForCtx(ctx, mockDb) {
			strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			liveDest := liveDestination(ctx, input)
			fallbackPool := rd.pass1
			if len(fallbackPool) == 0 && rd.pass2 != nil {
				fallbackPool, _ = rd.pass2()
			}
			if len(fallbackPool) == 0 && rd.outsidePool != nil {
				fallbackPool = rd.outsidePool.orderOutsideBucket(mockDb, rd.outsidePool.primary())
			}
			// Enforce released SchemaMatch header-presence, content-type, and
			// body-type checks before any outside fallback runs.
			if len(fallbackPool) > 0 {
				var headerValid []*models.Mock
				for _, fm := range fallbackPool {
					if h.outsideCandidateMatchesReleasedHeadersAndType(ctx, input, fm, mockDb, headerNoise) {
						headerValid = append(headerValid, fm)
					}
				}
				fallbackPool = headerValid
			}
			if len(fallbackPool) > 0 && len(input.body) > 0 && pkg.IsJSON(input.body) {
				bm, bErr := h.PerformBodyMatch(ctx, fallbackPool, input.body)
				if bErr != nil {
					fallbackPool = nil
				} else {
					fallbackPool = bm
				}
			}
			if len(fallbackPool) > 0 {
				if receipt := h.selectOutsideChangedWriteReceiptFallback(ctx, input, liveDest, mockDb, strictN, fallbackPool); receipt != nil {
					if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
						_ = dbUsed.MarkMockAsUsed(*receipt)
					}
					noteServedAs(how, false, false)
					return true, h.renderOutsidePickedMock(input, receipt), nil, false, nil
				}
				if ruleAPicked := h.selectOutsideRuleASecondLook(ctx, input, liveDest, mockDb, strictN, fallbackPool, userBodyNoise); ruleAPicked != nil {
					noteServedAs(how, false, false)
					nonConsuming := !isOutsideCallInGap(mockDb) && len(fallbackPool) > 1 && requestHasClockDateOrTime(input) && !isHTTPDataFreeWrite(input, ruleAPicked)
					if how != nil && nonConsuming {
						how.nonConsumingRuleA = true
					}
					if !nonConsuming {
						if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
							_ = dbUsed.MarkMockAsUsed(*ruleAPicked)
						}
					}
					return true, ruleAPicked, nil, false, nil
				}
			}
		}
		return rd.miss(&matchDiag{phase: models.MatchPhaseSchema})
	}

	if ce := h.Logger.Check(zap.DebugLevel, "http mock schema match results"); ce != nil {
		ce.Write(zap.Int("schema_matched", len(schemaMatched)),
			zap.Int("total_http_mocks", len(rd.pass1)))
	}

	schemaMatched = preferLatestStartupBoot(schemaMatched, own, integrations.StartupCutoffOf(mockDb))
	redactSet := httpSetMayHaveRedactedURL(mockDb)
	var urlRes []*regexp.Regexp
	if redactSet {
		urlRes = compileURLNoise(h.Logger, urlNoise)
		sortByRedactedURLSlots(input, schemaMatched, urlRes)
	}

	// Under ExactMatching(), schemaMatchTolerateAbsentHeaders already ran full
	// strictDiff (head, body, clocks, declaredClockFields/noiseBarred, JWT,
	// envrewrite, and 64-bit JSON numbers) and proved every diff is solely in
	// toleratedKeys. Serve directly in record order (with login-header ranking
	// and session cursor progression) without delegating body acceptance to
	// laxPasses's exactBodyMatchCtx / SameCallDrift.
	if headerTolerated && exactMatchingForCtx(ctx, mockDb) {
		if redactSet {
			bestTier, minSlots := preferFewerRedactedURLFits(input, schemaMatched, urlRes)
			if minSlots > 0 && ambiguousRedactedURLFits(input, bestTier, urlRes, minSlots) {
				return false, nil, nil, false, errAmbiguousRedactedURL
			}
			schemaMatched = bestTier
		}
		schemaMatched = preferLatestStartupBoot(schemaMatched, own, integrations.StartupCutoffOf(mockDb))
		liveDest := liveDestination(ctx, input)
		strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
		var rollbackLogin func()
		var emitLoginNotice func(*models.Mock)
		schemaMatched, rollbackLogin, emitLoginNotice = h.rankLoginHeaderFits(input, liveDest, schemaMatched, mockDb, strictN)
		bestMatch := schemaMatched[0]
		var commitCursor func()
		if own != nil && !own(bestMatch) && statefulMocks && bestMatch.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			if cs, ok := mockDb.(integrations.MockCursor); ok {
				group := make([]*models.Mock, 0, len(schemaMatched))
				for _, m := range schemaMatched {
					if !own(m) && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && sameLoginHeaderValues(m, bestMatch, strictN) {
						group = append(group, m)
					}
				}
				if len(group) > 1 {
					sort.SliceStable(group, func(i, j int) bool { return recordedBefore(group[i], group[j]) })
					idx, cm := servedPick(group, cs)
					bestMatch, commitCursor = group[idx], cm
				}
			}
		}
		served, claimed, err := h.claim(ctx, bestMatch, mockDb, nil, nil)
		if err != nil {
			if rollbackLogin != nil {
				rollbackLogin()
			}
			return false, nil, nil, false, err
		}
		if !claimed {
			if rollbackLogin != nil {
				rollbackLogin()
			}
			return false, nil, nil, true, nil
		}
		recordServedAbsentExcusedForHTTP(ctx, mockDb, bestMatch, input, headerNoise, true)
		recordPass1ToleratedAbsentHeaders(ctx, how, mockDb, bestMatch, input, toleratedKeys)
		if commitCursor != nil {
			commitCursor()
		}
		if emitLoginNotice != nil {
			emitLoginNotice(served)
		}
		noteServedAs(how, false, false)
		return true, served, nil, false, nil
	}

	laxExact := exactMatchingForCtx(ctx, mockDb)
	if _, pinned := exactMatchingPinned(ctx); !pinned {
		if s := storeOf(ctx); s != nil {
			laxExact = exactMatchingFor(s)
		}
	}

	outsideCall, _ := outsideTestPinned(ctx)
	if !idVaried && !laxExact && len(schemaMatched) > 0 && input.url != nil {
		anyURLDiff := false
		for _, m := range schemaMatched {
			if m != nil && !mockMatchesExactPathAndQuery(input, m) {
				anyURLDiff = true
				break
			}
		}
		if anyURLDiff {
			strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			liveDest := liveDestination(ctx, input)
			servedTracker := servedInReplayFor(mockDb)
			oneLoginTr := h.oneLoginCITrackerFor(mockDb)
			inGap := outsideCall && isOutsideCallInGap(mockDb)
			exactOrServing := !outsideCall && (exactMatchingForCtx(ctx, mockDb) || integrations.ExactServing(mockDb))
			filtered := make([]*models.Mock, 0, len(schemaMatched))
			for _, m := range schemaMatched {
				if m == nil {
					continue
				}
				if !mockMatchesExactPathAndQuery(input, m) {
					var appOrClock, hasAppOrClock bool
					if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) {
						appOrClock = h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, m, strictN, false)
						hasAppOrClock = true
						verdict := dynamicval.VerdictUnclear
						if appOrClock {
							verdict = dynamicval.VerdictAppMinted
						}
						if integrations.BorrowedByChangedCall(mockDb, m.Name, verdict) {
							continue
						}
					}
					if outsideCall || isTrackerAheadStore(mockDb) {
						if !h.allowOutsideChangedValueForMockPrechecked(ctx, mockDb, input, liveDest, m, strictN, servedTracker, oneLoginTr, inGap, true, appOrClock, hasAppOrClock, callReadMemo) {
							continue
						}
					} else if exactOrServing {
						clockOnly := !isHTTPDataFreeWrite(input, m)
						allowed := false
						if hasAppOrClock && !clockOnly {
							allowed = appOrClock
						} else if !hasAppOrClock || appOrClock {
							allowed = h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, m, strictN, clockOnly)
						}
						if !allowed && !allowHTTPOutsideRecordingChangedValue(mockDb, input, m) {
							continue
						}
					}
				}
				filtered = append(filtered, m)
			}
			rawBeforeIDFilter := schemaMatched
			schemaMatched = filtered
			if len(schemaMatched) == 0 {
				if outsideCall && !laxExact && hasOutsideGuardPhaseInfo(mockDb) && len(rawBeforeIDFilter) > 0 {
					if _, pauseRefused, handled := h.resolveOutsideBeforeFuzzy(ctx, input, liveDest, mockDb, strictN, rawBeforeIDFilter, rd.outsidePool, true, false, true); handled && pauseRefused {
						return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true})
					}
				}
				return rd.miss(&matchDiag{phase: models.MatchPhaseStrict})
			}
		}
	}
	if outsideCall && isNarrowOutsideHTTPWrite(input) && idVaried && !laxExact &&
		(!isBucketRepeatableRead(ctx) || httpSchemaMatchedAllUnmarked(schemaMatched)) &&
		(!isReadOnlyOrLookupHTTPInput(input) || len(h.byteEqualBodyMatches(input.body, schemaMatched)) == 0) {
		strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
		liveDest := liveDestination(ctx, input)
		rawOutsideCands := schemaMatched
		var pauseRefused bool
		schemaMatched, pauseRefused = h.filterOutsideChangedWriteCandidatesWithPause(ctx, input, liveDest, mockDb, strictN, rawOutsideCands, rd.outsidePool, true)
		if pauseRefused {
			return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: nil, outsidePauseRefused: true})
		}
		if len(schemaMatched) == 0 {
			if receipt := h.selectOutsideChangedWriteReceiptFallback(ctx, input, liveDest, mockDb, strictN, rawOutsideCands); receipt != nil && httpFinalMayServe(ctx, mockDb, input, receipt, rawOutsideCands) {
				noteServedAs(how, false, false)
				return true, h.renderOutsidePickedMock(input, receipt), nil, false, nil
			}
			if ruleAPicked := h.selectOutsideRuleASecondLook(ctx, input, liveDest, mockDb, strictN, rawOutsideCands, userBodyNoise); ruleAPicked != nil {
				noteServedAs(how, false, false)
				if how != nil && !isOutsideCallInGap(mockDb) && len(rawOutsideCands) > 1 && requestHasClockDateOrTime(input) && !isHTTPDataFreeWrite(input, ruleAPicked) {
					how.nonConsumingRuleA = true
				}
				return true, ruleAPicked, nil, false, nil
			}
			return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: schemaMatched})
		}
	}
	// Exact body match
	// A value the obfuscator redacted is excused there, but one that
	// keploy.yml's request-body patterns guard holds the live value.
	heldFn := func(m *models.Mock) bool {
		return len(noiseEngine.PatternDrift(m, input.body, userBodyNoise)) == 0
	}
	var (
		ok                    bool
		bestMatch             *models.Mock
		maskedExactBodySignIn bool
		exactByteGroup        bool
	)
	skipExactBodyForOutsideChanged := false
	if outsideCall && !laxExact && hasOutsideGuardPhaseInfo(mockDb) && !isNarrowOutsideHTTPWrite(input) && len(schemaMatched) > 0 {
		if _, _, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched || !isReadOnlyHTTPInput(input) {
			anyExactURL := false
			for _, m := range schemaMatched {
				if m != nil && mockMatchesExactPathAndQuery(input, m) {
					anyExactURL = true
					break
				}
			}
			if !anyExactURL {
				skipExactBodyForOutsideChanged = true
			}
		}
	}
	if skipExactBodyForOutsideChanged {
		// Changed URL/query on an outside-of-test non-write call (e.g. GET
		// /poll?ts=<new> or GET /ping?ts=<new>): do not short-circuit on empty
		// body equality "" == ""; let resolveOutsideBeforeFuzzy apply
		// DecideOutsideChangedCall (receipt headers vs differing bodies).
	} else if redactSet {
		var matchedBodies []*models.Mock
		if outsideCall && !laxExact && hasOutsideGuardPhaseInfo(mockDb) && len(input.body) > 0 {
			// Between tests / at startup with pause phase info, only true
			// byte-equal / env-rewritten Pass-1 bodies may short-circuit here;
			// value-regex Mock.Noise Pass-2 fits must reach the pause guard.
			matchedBodies, _, _ = h.exactBodyChunkForRedactionCtx(ctx, input, urlRes, schemaMatched, heldFn)
		} else {
			matchedBodies = h.exactBodyMatchesForRedactionCtx(ctx, input, urlRes, schemaMatched, heldFn)
		}
		if len(matchedBodies) > 0 {
			bestTier, minSlots := preferFewerRedactedURLFits(input, matchedBodies, urlRes)
			// Do not let a redacted-URL Pass-2 match short-circuit ahead of a
			// strictly more specific (lower-slot) literal-URL mock that matches
			// via learned/user ReqBodyNoise (sameCallBodies) or Spec.Correlations.
			yieldToLowerSlot := false
			if minSlots > 0 {
				var lowerSlot []*models.Mock
				for _, m := range schemaMatched {
					if httpURLRedactedSlots(input, m, urlRes) < minSlots {
						lowerSlot = append(lowerSlot, m)
					}
				}
				if len(lowerSlot) > 0 {
					lowerFresh := integrations.WithoutKept(mockDb, lowerSlot)
					if len(lowerFresh) > 0 {
						if mockCorrelation && !laxExact && len(input.body) > 0 && len(h.correlationMatches(input.body, lowerFresh, true)) > 0 {
							yieldToLowerSlot = true
						} else if len(h.sameCallBodies(lowerFresh, callBody.get(), userBodyNoise)) > 0 {
							yieldToLowerSlot = true
						}
					}
				}
			}
			if !yieldToLowerSlot {
				if ambiguousRedactedURLFits(input, bestTier, urlRes, minSlots) {
					return false, nil, nil, false, errAmbiguousRedactedURL
				}
				bestTier = preferLatestStartupBoot(bestTier, own, integrations.StartupCutoffOf(mockDb))
				if len(bestTier) > 1 {
					bestTier = filterMocksByHTTPSelectorHeaders(input, bestTier, headerNoise)
				}
				if httpStoreExactMatching(mockDb) && len(bestTier) > 1 {
					if personCands, personMatched := h.filterMocksByRequestPerson(input, bestTier); personMatched && len(personCands) > 0 {
						bestTier = personCands
					}
					liveH := buildLiveHeaderLower(input.header)
					if len(bestTier) > 1 && anyFitHasExactLogin(bestTier, liveH) {
						sameLoginCands := make([]*models.Mock, 0, len(bestTier))
						for _, m := range bestTier {
							if anyFitHasExactLogin([]*models.Mock{m}, liveH) {
								sameLoginCands = append(sameLoginCands, m)
							}
						}
						if len(sameLoginCands) > 0 {
							bestTier = sameLoginCands
						}
					}
				}
				if h.isMaskedBodySignInIndistinguishable(input, bestTier) {
					ordered := earliestRecordedSameDest(liveDestination(ctx, input), bestTier)
					sameBody := filterSameRecordedBody(ordered, ordered[0])
					if len(sameBody) > 1 {
						bestTier = sameBody
					} else {
						maskedExactBodySignIn = true
						bestTier = ordered
					}
				}
				if len(bestTier) > 1 && requestHasClockDateOrTime(input) {
					strictNDate := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
					bestTier = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, liveDestination(ctx, input), strictNDate, bestTier, integrations.AppClockNow(mockDb, time.Now()))
				}
				bestMatch = bestTier[0]
				schemaMatched = bestTier
				exactByteGroup = true
				ok = true
			}
		}
	} else {
		// Collect all byte-equal-body matches first before applying person or
		// login tie-breaking so a byte-equal recording under another login is
		// never dropped in favor of a different body that shares the login.
		byteEq := h.byteEqualBodyMatches(input.body, schemaMatched)
		if len(byteEq) > 0 {
			if len(byteEq) > 1 {
				byteEq = filterMocksByHTTPSelectorHeaders(input, byteEq, headerNoise)
			}
			if httpStoreExactMatching(mockDb) && len(byteEq) > 1 {
				if personCands, personMatched := h.filterMocksByRequestPerson(input, byteEq); personMatched && len(personCands) > 0 {
					byteEq = personCands
				}
				liveH := buildLiveHeaderLower(input.header)
				if len(byteEq) > 1 && anyFitHasExactLogin(byteEq, liveH) {
					sameLoginCands := make([]*models.Mock, 0, len(byteEq))
					for _, m := range byteEq {
						if anyFitHasExactLogin([]*models.Mock{m}, liveH) {
							sameLoginCands = append(sameLoginCands, m)
						}
					}
					if len(sameLoginCands) > 0 {
						byteEq = sameLoginCands
					}
				}
			}
			if h.isMaskedBodySignInIndistinguishable(input, byteEq) {
				ordered := earliestRecordedSameDest(liveDestination(ctx, input), byteEq)
				sameBody := filterSameRecordedBody(ordered, ordered[0])
				if len(sameBody) > 1 {
					byteEq = sameBody
				} else {
					maskedExactBodySignIn = true
					byteEq = ordered
				}
			} else if outsideCall && idVaried && len(byteEq) > 1 && requestHasClockDateOrTime(input) &&
				(input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input)) {
				// For time-only dated path reads between tests (e.g. GET /reports/<time>),
				// prefer unserved recordings first in recorded order so consecutive pauses
				// each receive their own pause's recording instead of repeating the first.
				st := servedInReplayFor(mockDb)
				var unserved []*models.Mock
				for _, m := range byteEq {
					if m == nil {
						continue
					}
					if !integrations.IsRecordingUsed(mockDb, m) && (st == nil || !st.wasServedInReplay(m.Name)) {
						unserved = append(unserved, m)
					}
				}
				if len(unserved) > 0 && len(unserved) < len(byteEq) {
					byteEq = unserved
				}
			}
			if len(byteEq) > 1 && requestHasClockDateOrTime(input) {
				strictNDate := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
				byteEq = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, liveDestination(ctx, input), strictNDate, byteEq, integrations.AppClockNow(mockDb, time.Now()))
			}
			bestMatch = byteEq[0]
			if len(byteEq) < len(schemaMatched) {
				schemaMatched = byteEq
			}
			exactByteGroup = true
			ok = true
		} else {
			bodyCands := schemaMatched
			if httpStoreExactMatching(mockDb) && len(bodyCands) > 1 {
				if personCands, personMatched := h.filterMocksByRequestPerson(input, bodyCands); personMatched && len(personCands) > 0 {
					bodyCands = personCands
				}
				liveH := buildLiveHeaderLower(input.header)
				if len(bodyCands) > 1 && anyFitHasExactLogin(bodyCands, liveH) {
					sameLoginCands := make([]*models.Mock, 0, len(bodyCands))
					for _, m := range bodyCands {
						if anyFitHasExactLogin([]*models.Mock{m}, liveH) {
							sameLoginCands = append(sameLoginCands, m)
						}
					}
					if len(sameLoginCands) > 0 {
						bodyCands = sameLoginCands
					}
				}
			}
			if h.isMaskedBodySignInIndistinguishable(input, bodyCands) {
				ordered := earliestRecordedSameDest(liveDestination(ctx, input), bodyCands)
				sameBody := filterSameRecordedBody(ordered, ordered[0])
				if len(sameBody) > 1 {
					bodyCands = sameBody
				} else {
					maskedExactBodySignIn = true
					bodyCands = ordered
				}
			}
			// Between tests / at startup with pause phase info, a non-byte-equal
			// body that only matches via Mock.Noise value-regexes is a marked
			// changed outside call and must go through the shared pause guard
			// (filterOutsideChangedWriteCandidatesWithPause / resolveOutsideBeforeFuzzy)
			// rather than short-circuiting here.
			deferMarkedBodyToPause := outsideCall && !laxExact && hasOutsideGuardPhaseInfo(mockDb) && len(input.body) > 0
			if !deferMarkedBodyToPause {
				ok, bestMatch = h.exactBodyMatchCtx(ctx, input.body, bodyCands, heldFn)
				if ok && len(bodyCands) < len(schemaMatched) {
					schemaMatched = bodyCands
				}
			}
		}
	}
	if ok {
		isReadLookup := isReadOnlyOrLookupHTTPInput(input)
		if exactByteGroup && !headerTolerated &&
			(isReadLookup || (bestMatch != nil && bestMatch.TestModeInfo.Consume == models.ConsumeCursorSaturate)) &&
			len(schemaMatched) > 0 && (own == nil || !own(schemaMatched[0])) {
			strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			if len(schemaMatched) > 1 {
				hasAnyMarks := hasGlobalNoiseMarkings(strictN)
				if !hasAnyMarks {
					for _, sm := range schemaMatched {
						if sm != nil && (len(sm.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(sm)) {
							hasAnyMarks = true
							break
						}
					}
				}
				if hasAnyMarks {
					liveDest := liveDestination(ctx, input)
					unmaskedN := unmaskedStrictNoise(strictN)
					unmaskedN.noiseStrict = false
					checkHdrLiteral := hasUserMarkedHeaderNoise(strictN)
					literalFits := make([]*models.Mock, 0, len(schemaMatched))
					for _, sm := range schemaMatched {
						if sm != nil && strictFitsMock(ctx, input, liveDest, sm, unmaskedN) &&
							(!checkHdrLiteral || mockMatchesUserMarkedHeadersLiterally(input, sm, strictN)) {
							literalFits = append(literalFits, sm)
						}
					}
					if len(literalFits) > 0 && len(literalFits) < len(schemaMatched) {
						schemaMatched = literalFits
						bestMatch = literalFits[0]
					}
				}
			}
			if len(schemaMatched) > 1 {
				if cur := preferHTTPPresentPauseExactReads(mockDb, schemaMatched, !isReadLookup); len(cur) < len(schemaMatched) {
					schemaMatched = cur
					bestMatch = cur[0]
				}
			}
			if isReadLookup {
				if curP, schedP, hasP := integrations.CurrentPauseIndex(mockDb); hasP && schedP != nil && curP > 0 {
					hasCur := false
					for _, sm := range schemaMatched {
						if rp, placed := integrations.RecordingPauseIndex(schedP, sm); !placed || rp == curP {
							hasCur = true
							break
						}
					}
					if !hasCur {
						if lastSpent := findLastSpentPresentPauseExactRead(ctx, mockDb, input, liveDestination(ctx, input), strictN); lastSpent != nil {
							schemaMatched = []*models.Mock{lastSpent}
							bestMatch = lastSpent
							statefulMocks = false
							ctx = context.WithValue(ctx, bucketRepeatableReadKey{}, true)
						}
					}
				}
			}
		}
		var commitCursor func()
		isReadOnlyExact := input.method == http.MethodGet || input.method == http.MethodHead || (bestMatch != nil && isReadOnlyHTTPMock(bestMatch))
		if maskedExactBodySignIn {
			// Indistinguishable masked body-token sign-in: keep earliest
			// recording in recorded order (matching baseline) instead of
			// advancing or saturating a stateful cursor onto another user.
		} else if outsideCall && isReadOnlyExact && exactByteGroup && !idVaried && !headerTolerated && !laxExact && !integrations.ExactServing(mockDb) && len(schemaMatched) > 1 {
			// Outside-of-test READ with equal request: never step backward to
			// an older recording (used or unused leftover from an earlier
			// test); advance to the next unused newer recording, or repeat the
			// newest already-given recording.
			bestMatch, commitCursor = h.pickOutsideReadNoStale(mockDb, schemaMatched, rd.outsidePool)
		} else if !headerTolerated {
			// Stateful dependency: when several recorded responses share this
			// exact request (a counter, a created-then-read row), serve them in
			// record order via a per-request cursor instead of always the first,
			// then saturate on the last. No-op for a single recording.
			var answered *answeredSequence
			bestMatch, commitCursor, answered = h.cursorPickForOutside(bestMatch, schemaMatched, own, mockDb, statefulMocks, laxExact, rd.outsidePool)
			if answered != nil {
				return rd.miss(&matchDiag{phase: models.MatchPhaseExhausted, schemaMatched: schemaMatched, answered: answered})
			}
		} else if own != nil && !own(bestMatch) {
			bestMatch, commitCursor = h.cursorPickSessionOnly(bestMatch, schemaMatched, own, mockDb, statefulMocks)
		}
		if ce := h.Logger.Check(zap.DebugLevel, "exact body match found"); ce != nil {
			ce.Write(zap.String("mock name", bestMatch.Name))
		}
		// Exact (byte-equal) body — nothing drifted, so no noise to detect.
		// A per-test recording served here is kept for its test's
		// byte-identical repeats (updateMock), except in the Pass-1 guarded
		// absent-header fallback tier where record-order consume-on-serve
		// applies strictly.
		claimCtx := ctx
		if !headerTolerated {
			claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
			if idVaried {
				claimCtx = context.WithValue(claimCtx, idVariedKey{}, true)
			}
		}
		served, claimed, err := h.claim(claimCtx, bestMatch, mockDb, nil, nil)
		if err != nil {
			return false, nil, nil, false, err
		}
		if !claimed {
			return false, nil, nil, true, nil
		}
		recordServedAbsentExcusedForHTTP(ctx, mockDb, bestMatch, input, headerNoise, false)
		if isReadOnlyExact {
			if st := servedInReplayFor(mockDb); st != nil {
				st.recordServedWithDateSig(bestMatch.Name, liveReadDateSignature(input))
				if !idVaried && mockMatchesExactPathAndQuery(input, bestMatch) {
					st.recordServedOwnExact(bestMatch.Name)
				}
			}
		}
		if headerTolerated {
			recordPass1ToleratedAbsentHeaders(ctx, how, mockDb, bestMatch, input, toleratedKeys)
		}
		// Advance the cursor only now the response is actually served, so a
		// failed claim + retry does not skip a recorded response.
		if commitCursor != nil {
			commitCursor()
		}
		noteServedAs(how, idVaried, false)
		recordHTTPUnmatchedRedactedURLNotice(mockDb, input, served, urlRes)
		return true, served, nil, false, nil
	}

	// A per-test recording kept for its test's repeats (updateMock) answers
	// a byte-identical repeat only, through the exact-body pass above: no
	// later pass, which matches requests that differ, may serve it again.
	schemaMatched = integrations.WithoutKept(mockDb, schemaMatched)
	if len(schemaMatched) == 0 {
		return rd.miss(&matchDiag{phase: models.MatchPhaseSchema, keptOnly: true})
	}
	if outsideCall {
		liveDest := liveDestination(ctx, input)
		if diskHit, diskErr := h.tryFindExactAppStartDiskMock(ctx, mockDb, input, liveDest, headerNoise); diskErr != nil {
			if h.Logger != nil {
				h.Logger.Debug("app-start exact disk lookup fell through on error", zap.Error(diskErr))
			}
		} else if diskHit != nil {
			noteServedAs(how, false, false)
			return true, diskHit, nil, false, nil
		}
	}
	if len(schemaMatched) > 0 {
		liveDest := liveDestination(ctx, input)
		strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
		servedTracker := servedInReplayFor(mockDb)
		filtered := make([]*models.Mock, 0, len(schemaMatched))
		multiExactURLPollWrite := outsideCall && input.method == http.MethodPost &&
			input.url != nil && isHTTPOutsidePollHeartbeatPath(input.url.Path) &&
			hasMultipleExactURLWritesInPool(schemaMatched, input)
		oneLoginTr := h.oneLoginCITrackerFor(mockDb)
		inGap := outsideCall && isOutsideCallInGap(mockDb)
		exactOrServing := !outsideCall && (exactMatchingForCtx(ctx, mockDb) || integrations.ExactServing(mockDb))
		narrowOutsideWrite := outsideCall && isNarrowOutsideHTTPWrite(input)
		// When a late background/outside narrow write arrives while the next test
		// is open (runner not held) and every candidate belongs outside every
		// test, let it reach resolveOutsideBeforeFuzzy ->
		// DecideInOpenTestOutsideChangedCall instead of dropping bare changed
		// writes here and falling through to unrestricted background fallback.
		inOpenOutsideWrite := !outsideCall && !laxExact && isNarrowOutsideHTTPWrite(input) && hasOutsideGuardPhaseInfo(mockDb) && allHTTPMocksOutsideEveryTest(mockDb, own, schemaMatched)
		readOnlyInput := isReadOnlyHTTPInput(input)
		outsideLoginRoute := outsideCall && !narrowOutsideWrite && h.isOutsideLoginTokenRouteOrBody(input, schemaMatched)
		soleOutsideLogin := outsideLoginRoute && countDistinctUnreadableLoginsAtRoute(schemaMatched, input) <= 1
		distinctLoginCount := 0
		if outsideLoginRoute {
			distinctLoginCount = countDistinctLoginRecordingsAtRoute(schemaMatched, input)
		}
		shapeDataFree := outsideCall && !narrowOutsideWrite && isHTTPShapeDataFreeFromAnswers(input, schemaMatched)
		for _, m := range schemaMatched {
			if m == nil {
				continue
			}
			if hasDatedTextDiffMismatch(ctx, mockDb, input, liveDest, m, strictN) {
				continue
			}
			var appOrClock, hasAppOrClock bool
			if !isBucketRepeatableRead(ctx) && integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) {
				appOrClock = h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, m, strictN, false)
				hasAppOrClock = true
				verdict := dynamicval.VerdictUnclear
				if appOrClock {
					verdict = dynamicval.VerdictAppMinted
				}
				if integrations.BorrowedByChangedCall(mockDb, m.Name, verdict) {
					continue
				}
			}
			if !outsideCall {
				if !readOnlyInput && (integrations.IsOutsideEveryTestRecording(mockDb, m) || httpIsLockRenewalWrite(input, m)) {
					if httpWriteDiffDisallowed(ctx, mockDb, input, m, strictDiff(ctx, input, liveDest, m, strictN), isHTTPDataFreeWrite(input, m)) {
						continue
					}
				}
				if isTrackerAheadStore(mockDb) && hasOutsideGuardPhaseInfo(mockDb) && (isReadOnlyHTTPInput(input) || isReadOnlyHTTPMock(m)) {
					if !h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, liveDest, m, strictN, schemaMatched, callReadMemo) {
						continue
					}
				} else if exactOrServing && !inOpenOutsideWrite {
					if own != nil && own(m) && !integrations.IsOutsideEveryTestRecording(mockDb, m) {
						recPath, _ := recordedStrictURL(m)
						if recPath != input.url.Path && httpOwnCoarsePathCouldMatch(recPath, input.url.Path) {
							filtered = append(filtered, m)
							continue
						}
					}
					clockOnly := !isHTTPDataFreeWrite(input, m)
					allowed := false
					if hasAppOrClock && !clockOnly {
						allowed = appOrClock
					} else if !hasAppOrClock || appOrClock {
						allowed = h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, m, strictN, clockOnly)
					}
					if !allowed && !allowHTTPOutsideRecordingChangedValue(mockDb, input, m) {
						continue
					}
				}
			} else if !narrowOutsideWrite {
				if outsideLoginRoute && h.outsideLoginTokenCandidateAllowed(ctx, mockDb, input, liveDest, m, strictN, soleOutsideLogin) {
					filtered = append(filtered, m)
					continue
				}
				if outsideLoginRoute {
					if lf, okCI := h.outsideCISignInFallbackAllowedWithCount(ctx, mockDb, input, liveDest, m, strictN, distinctLoginCount); okCI {
						integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
							Protocol: "http",
							Kind:     integrations.UncertainKindChangedValue,
							MockName: m.Name,
							Field:    lf,
							Reason:   "single recorded login with CI credentials",
						})
						filtered = append(filtered, m)
						continue
					}
				}
				if multiExactURLPollWrite && !h.outsideDiffsHaveIDOrEcho(ctx, mockDb, input, liveDest, m, strictN) {
					if !readOnlyInput && httpWriteDiffDisallowed(ctx, mockDb, input, m, strictDiff(ctx, input, liveDest, m, strictN), true) {
						continue
					}
					filtered = append(filtered, m)
					continue
				}
				if shapeDataFree {
					if !isReadOnlyHTTPInput(input) && httpWriteDiffDisallowed(ctx, mockDb, input, m, strictDiff(ctx, input, liveDest, m, strictN), true) {
						continue
					}
					filtered = append(filtered, m)
					continue
				}
				if !isBucketRepeatableRead(ctx) {
					enforceSingle := readOnlyInput || !mockMatchesExactPathAndQuery(input, m)
					if !h.allowOutsideChangedValueForMockPrechecked(ctx, mockDb, input, liveDest, m, strictN, servedTracker, oneLoginTr, inGap, enforceSingle, appOrClock, hasAppOrClock, callReadMemo) {
						continue
					}
				}
			}
			filtered = append(filtered, m)
		}
		rawBeforeOutsideFilter := schemaMatched
		schemaMatched = filtered
		if len(schemaMatched) == 0 {
			if ((outsideCall && !narrowOutsideWrite) || (!outsideCall && isNarrowOutsideHTTPWrite(input) && allHTTPMocksOutsideEveryTest(mockDb, own, rawBeforeOutsideFilter))) && !laxExact && hasOutsideGuardPhaseInfo(mockDb) && len(rawBeforeOutsideFilter) > 0 {
				if _, pauseRefused, handled := h.resolveOutsideBeforeFuzzy(ctx, input, liveDest, mockDb, strictN, rawBeforeOutsideFilter, rd.outsidePool, idVaried, false, true); handled && pauseRefused {
					return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true})
				}
			}
			return rd.miss(&matchDiag{phase: models.MatchPhaseStrict})
		}
	}
	outsideWriteVerified := false
	if outsideCall && isNarrowOutsideHTTPWrite(input) && !laxExact && !isBucketRepeatableRead(ctx) {
		strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
		liveDest := liveDestination(ctx, input)
		rawOutsideCands := schemaMatched
		var pauseRefused bool
		schemaMatched, pauseRefused = h.filterOutsideChangedWriteCandidatesWithPause(ctx, input, liveDest, mockDb, strictN, rawOutsideCands, rd.outsidePool, false)
		if pauseRefused {
			return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: nil, outsidePauseRefused: true})
		}
		if len(schemaMatched) > 0 {
			outsideWriteVerified = true
		}
		if len(schemaMatched) == 0 {
			if receipt := h.selectOutsideChangedWriteReceiptFallback(ctx, input, liveDest, mockDb, strictN, rawOutsideCands); receipt != nil && httpFinalMayServe(ctx, mockDb, input, receipt, rawOutsideCands) {
				if noiseEngine != nil && noiseEngine.DetectionEnabled() && !schemaNoiseStrict {
					if detected, _ := noiseEngine.Detect(receipt, input.body, userBodyNoise); len(detected) > 0 {
						if claimedMock, claimed, cErr := h.claim(ctx, receipt, mockDb, detected, nil); cErr == nil && claimed && claimedMock != nil {
							return true, h.renderOutsidePickedMock(input, claimedMock), nil, false, nil
						}
					}
				}
				if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
					_ = dbUsed.MarkMockAsUsed(*receipt)
				}
				return true, h.renderOutsidePickedMock(input, receipt), nil, false, nil
			}
			if ruleAPicked := h.selectOutsideRuleASecondLook(ctx, input, liveDest, mockDb, strictN, rawOutsideCands, userBodyNoise); ruleAPicked != nil {
				nonConsuming := !isOutsideCallInGap(mockDb) && len(rawOutsideCands) > 1 && requestHasClockDateOrTime(input) && !isHTTPDataFreeWrite(input, ruleAPicked)
				if how != nil && nonConsuming {
					how.nonConsumingRuleA = true
				}
				if !nonConsuming && noiseEngine != nil && noiseEngine.DetectionEnabled() && !schemaNoiseStrict {
					if detected, _ := noiseEngine.Detect(ruleAPicked, input.body, userBodyNoise); len(detected) > 0 {
						if claimedMock, claimed, cErr := h.claim(ctx, ruleAPicked, mockDb, detected, nil); cErr == nil && claimed && claimedMock != nil {
							return true, claimedMock, nil, false, nil
						}
					}
				}
				if !nonConsuming {
					if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
						_ = dbUsed.MarkMockAsUsed(*ruleAPicked)
					}
				}
				return true, ruleAPicked, nil, false, nil
			}
			return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: schemaMatched})
		}
	} else if len(schemaMatched) > 1 {
		// Auth/login/token routes (where isNarrowOutsideHTTPWrite is false)
		// and multi-user calls must narrow by readable person identity and
		// workload service account before correlation, body-schema, or fuzzy
		// matching so swapped replay order never cross-serves users.
		if personCands, personMatched := h.filterMocksByRequestPerson(input, schemaMatched); personMatched && len(personCands) > 0 {
			schemaMatched = personCands
		}
		if len(schemaMatched) > 1 {
			schemaMatched = narrowMocksByWorkloadSA(input, schemaMatched)
		}
	}

	schemaMatched = filterHTTPMayServeCandidates(ctx, mockDb, input, schemaMatched, schemaMatched)
	if len(schemaMatched) == 0 {
		return rd.miss(&matchDiag{phase: models.MatchPhaseStrict})
	}

	// App-random → dependency-echo correlation: a mock whose request carries
	// an app-minted random value the dependency reflects back won't byte-match
	// (the live value differs). Select it by matching every non-correlated
	// field, capture the live value, and render it into the served response —
	// run BEFORE the lenient key-schema / fuzzy passes so a correlated mock is
	// not served stale or rejected by strict noise.
	// Under the proven switch an echo is a variable of its call, followed
	// by the variable pass; shape-detected correlations are not honoured.
	var (
		okC      bool
		bestC    *models.Mock
		bindings map[string]string
	)
	if redactSet {
		if corrHits := h.correlationMatches(input.body, schemaMatched, mockCorrelation && !laxExact); len(corrHits) > 0 {
			corrMocks := make([]*models.Mock, len(corrHits))
			bindingsByMock := make(map[*models.Mock]map[string]string, len(corrHits))
			for i, ch := range corrHits {
				corrMocks[i] = ch.mock
				bindingsByMock[ch.mock] = ch.bindings
			}
			bestTier, minSlots := preferFewerRedactedURLFits(input, corrMocks, urlRes)
			if minSlots > 0 && ambiguousRedactedURLFits(input, bestTier, urlRes, minSlots) {
				return false, nil, nil, false, errAmbiguousRedactedURL
			}
			bestTier = preferLatestStartupBoot(bestTier, own, integrations.StartupCutoffOf(mockDb))
			bestC = bestTier[0]
			bindings = bindingsByMock[bestC]
			okC = true
		}
	} else {
		okC, bestC, bindings = h.correlationMatch(input.body, schemaMatched, mockCorrelation && !laxExact)
	}
	if okC {
		if ce := h.Logger.Check(zap.DebugLevel, "correlation match found"); ce != nil {
			ce.Write(zap.String("mock name", bestC.Name))
		}
		served, claimed, err := h.claim(ctx, bestC, mockDb, nil, bindings)
		if err != nil {
			return false, nil, nil, false, err
		}
		if !claimed {
			return false, nil, nil, true, nil
		}
		recordServedAbsentExcusedForHTTP(ctx, mockDb, bestC, input, headerNoise, false)
		if headerTolerated {
			recordPass1ToleratedAbsentHeaders(ctx, how, mockDb, bestC, input, toleratedKeys)
		}
		noteServedAs(how, idVaried, false)
		recordHTTPUnmatchedRedactedURLNotice(mockDb, input, served, urlRes)
		return true, served, nil, false, nil
	}

	shortListed := schemaMatched
	// Schema match for JSON bodies
	if pkg.IsJSON(input.body) {
		bodyMatched, err := h.PerformBodyMatch(ctx, schemaMatched, input.body)
		if err != nil {
			return false, nil, nil, false, err
		}

		// Strict enforcement (replay path): a candidate's recorded body
		// must be the call's, both ways and whole, except the user's
		// configured body noise and any learned req_body_noise paths. A
		// drift on a non-noise field, a field only one side holds among
		// them, rejects that candidate, so a changed-but-unmarked field
		// fails the test instead of being silently served. This applies
		// even to candidates with no learned noise — strict mode value-checks
		// the whole body, not just the lenient key/schema match above.
		beforeStrict := len(bodyMatched)
		if schemaNoiseStrict {
			strictMatched := h.filterStrictNoiseMatches(bodyMatched, callBody.get(), userBodyNoise)
			if len(strictMatched) == 0 && outsideWriteVerified && len(bodyMatched) > 0 {
				// filterOutsideChangedWriteCandidates already verified every
				// differing field on this mutating outside-of-test write is a
				// proved app-made value (UUID/ObjectId/ULID or moved clock) on
				// an unused recording; do not discard it as strict_noise_reject.
				strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
				liveDest := liveDestination(ctx, input)
				for _, bm := range bodyMatched {
					if h.outsideDiffsAllowedWithPolicy(ctx, mockDb, input, liveDest, bm, strictN, false) {
						strictMatched = append(strictMatched, bm)
					}
				}
			}
			bodyMatched = strictMatched
		}

		if len(bodyMatched) == 0 {
			h.Logger.Debug("No mock found with body schema match")
			phase := models.MatchPhaseBody
			if beforeStrict > 0 {
				phase = models.MatchPhaseStrict
			}
			return rd.miss(&matchDiag{phase: phase, schemaMatched: schemaMatched})
		}

		if len(bodyMatched) == 1 {
			if ce := h.Logger.Check(zap.DebugLevel, "body match found"); ce != nil {
				ce.Write(zap.String("mock name", bodyMatched[0].Name))
			}
			var detected map[string][]string
			if !headerTolerated {
				detected, _ = noiseEngine.Detect(bodyMatched[0], input.body, userBodyNoise)
				if hasExcusedAbsentHeaderNamesForHTTP(ctx, mockDb, bodyMatched[0], input, headerNoise) {
					detected = nil
				}
			}
			served, claimed, err := h.claim(ctx, bodyMatched[0], mockDb, detected, nil)
			if err != nil {
				return false, nil, nil, false, err
			}
			if !claimed {
				return false, nil, nil, true, nil
			}
			recordServedAbsentExcusedForHTTP(ctx, mockDb, bodyMatched[0], input, headerNoise, false)
			if headerTolerated {
				recordPass1ToleratedAbsentHeaders(ctx, how, mockDb, bodyMatched[0], input, toleratedKeys)
			}
			// The one recording whose body keys the call's holds is
			// another call's where a field only one of the two
			// bodies holds is outside noise (noteFieldsOnOneSide).
			noteServedAs(how, idVaried, false)
			h.noteFieldsOnOneSide(how, bodyMatched[0], callBody.get(), userBodyNoise)
			recordHTTPUnmatchedRedactedURLNotice(mockDb, input, served, urlRes)
			return true, served, nil, false, nil
		}

		// More than one match, perform fuzzy match
		shortListed = bodyMatched
	} else if schemaNoiseStrict {
		// A body that is not JSON (a form) is value-checked only where
		// keploy.yml's request-body patterns guard a field: they hold
		// both values, or the live one where the obfuscator redacted
		// the recorded one.
		var held []*models.Mock
		for _, m := range shortListed {
			if len(noiseEngine.PatternDrift(m, input.body, userBodyNoise)) == 0 {
				held = append(held, m)
			}
		}
		if len(held) == 0 {
			return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: schemaMatched})
		}
		shortListed = held
	}

	// Between tests (and for late background writes inside an open test whose
	// candidates are all outside-every-test recordings), never let
	// performFuzzyMatch pick a used or non-fitting recording or jump recorded
	// order: enforce exact-first, then login renewal, then
	// DecideOutsideChangedCall.
	if (outsideCall || (isNarrowOutsideHTTPWrite(input) && allHTTPMocksOutsideEveryTest(mockDb, own, shortListed))) && !laxExact && !isBucketRepeatableRead(ctx) && hasOutsideGuardPhaseInfo(mockDb) && len(shortListed) > 0 {
		if redactSet && len(shortListed) > 1 {
			bestTier, minSlots := preferFewerRedactedURLFits(input, shortListed, urlRes)
			if minSlots > 0 && ambiguousRedactedURLFits(input, bestTier, urlRes, minSlots) {
				return false, nil, nil, false, errAmbiguousRedactedURL
			}
		}
		strictN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
		liveDest := liveDestination(ctx, input)
		if pickedOutside, pauseRefused, handled := h.resolveOutsideBeforeFuzzy(ctx, input, liveDest, mockDb, strictN, shortListed, rd.outsidePool, idVaried, outsideWriteVerified, false); handled {
			if pauseRefused {
				return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: nil, outsidePauseRefused: true})
			}
			if pickedOutside != nil {
				var (
					detected   map[string][]string
					emitNotice func(*zap.Logger)
				)
				if !headerTolerated && noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() {
					strictN.noiseEngine = noiseEngine
					strictN.userBodyNoiseRaw = userBodyNoise
					baseOpts, _, _ := httpDynamicValOptions(mockDb)
					detected, emitNotice = h.evaluateDynamicClaimLearnGuard(ctx, input, liveDest, pickedOutside, shortListed, mockDb, strictN, baseOpts)
					if hasExcusedAbsentHeaderNamesForHTTP(ctx, mockDb, pickedOutside, input, headerNoise) {
						detected = nil
						emitNotice = nil
					}
				}
				claimCtx := ctx
				if h.isOutsideLoginTokenRouteOrBody(input, shortListed) && !provenswitch.On() && !integrations.ExactServing(mockDb) {
					claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
				}
				wasUsedBeforeClaim := integrations.IsRecordingUsed(mockDb, pickedOutside)
				isReadCall := isReadOnlyHTTPInput(input)
				var (
					served  *models.Mock
					claimed bool
					err     error
				)
				if len(detected) > 0 {
					checkClone := mocknoise.CloneWithLearnedNoise(pickedOutside, detected)
					served, claimed, err = h.claimAutoLearned(claimCtx, input, pickedOutside, checkClone, shortListed, mockDb, detected)
				} else {
					served, claimed, err = h.claim(claimCtx, pickedOutside, mockDb, nil, nil)
				}
				if err != nil {
					if !isReadCall {
						outsidePauseClaimsFor(mockDb).unreserve(pickedOutside.Name)
					}
					return false, nil, nil, false, err
				}
				if !claimed {
					if !isReadCall {
						outsidePauseClaimsFor(mockDb).unreserve(pickedOutside.Name)
						if wasUsedBeforeClaim {
							return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: nil, outsidePauseRefused: true})
						}
					}
					return false, nil, nil, true, nil
				}
				if emitNotice != nil {
					emitNotice(h.Logger)
				}
				recordServedAbsentExcusedForHTTP(ctx, mockDb, pickedOutside, input, headerNoise, false)
				if headerTolerated {
					recordPass1ToleratedAbsentHeaders(ctx, how, mockDb, pickedOutside, input, toleratedKeys)
				}
				noteServedAs(how, idVaried, false)
				recordHTTPUnmatchedRedactedURLNotice(mockDb, input, served, urlRes)
				return true, served, nil, false, nil
			}
		}
	}

	// A recording whose body is the call's outside the noise keploy.yml
	// declares and the record learned (sameCallBodies: compared both
	// ways and whole, so key order and spacing are no difference while
	// a field only one side holds is) is a recording
	// of this very call, and the call is served as its own: the first
	// of them in the order the store holds them (the test's own in
	// recorded order, then the session's), never the closest string,
	// so a noise value that changes on every run never changes which
	// recording serves it. Only when none is, the closest of several
	// recordings is a guess between calls.
	sameCall := h.sameCallBodies(shortListed, callBody.get(), userBodyNoise)
	isMatched := len(sameCall) > 0
	maskedBodySignIn := false
	if isMatched {
		if redactSet && len(sameCall) > 1 {
			bestTier, minSlots := preferFewerRedactedURLFits(input, sameCall, urlRes)
			if ambiguousRedactedURLFits(input, bestTier, urlRes, minSlots) {
				return false, nil, nil, false, errAmbiguousRedactedURL
			}
			sameCall = bestTier
		}
		if h.isMaskedBodySignInIndistinguishable(input, sameCall) {
			maskedBodySignIn = true
			sameCall = earliestRecordedSameDest(liveDestination(ctx, input), sameCall)
		}
		if len(sameCall) > 1 && input.url != nil && input.url.RawQuery != "" && (len(urlNoise) > 0 || anyMockHasQueryReqBodyNoise(sameCall)) {
			if own != nil {
				var ownSame []*models.Mock
				for _, m := range sameCall {
					if own(m) {
						ownSame = append(ownSame, m)
					}
				}
				if len(ownSame) > 0 {
					sameCall = ownSame
				}
			}
			sameCall = preferFewestRawQueryDiffsAndOverlap(input, sameCall)
		}
		bestMatch = sameCall[0]
	} else {
		// Pass-1 guarded absent-header fallback never reaches fuzzy
		// Levenshtein-body selection.
		if headerTolerated {
			return rd.miss(&matchDiag{phase: models.MatchPhaseBody, schemaMatched: shortListed})
		}
		if redactSet && len(shortListed) > 1 {
			bestTier, minSlots := preferFewerRedactedURLFits(input, shortListed, urlRes)
			if ambiguousRedactedURLFits(input, bestTier, urlRes, minSlots) {
				return false, nil, nil, false, errAmbiguousRedactedURL
			}
			shortListed = bestTier
		}
		if !isReadOnlyOrLookupHTTPInput(input) && isOutsideCallInGap(mockDb) && !isHTTPBeforeFirstTest(mockDb) {
			kept := make([]*models.Mock, 0, len(shortListed))
			for _, cand := range shortListed {
				if outsideGapPlainTextWriteBodyChanged(ctx, mockDb, input, cand) {
					continue
				}
				kept = append(kept, cand)
			}
			if len(kept) == 0 {
				return rd.miss(&matchDiag{phase: models.MatchPhaseBody, schemaMatched: shortListed})
			}
			shortListed = kept
		}
		if !headerTolerated && !isDryMatch(ctx) && !integrations.MockReplaySession(mockDb) &&
			noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() {
			laxLearnN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			laxLearnN.noiseStrict = schemaNoiseStrict
			laxLearnN.noiseEngine = noiseEngine
			laxLearnN.userBodyNoiseRaw = userBodyNoise
			liveDest := liveDestination(ctx, input)
			if lpServed, lpAns, lpRetry, lpErr := h.strictPickPass1Learn(ctx, input, liveDest, shortListed, own, mockDb, laxLearnN, statefulMocks, !schemaNoiseStrict); lpErr != nil {
				if errors.Is(lpErr, errLearnServeRefused) {
					return rd.miss(&matchDiag{phase: models.MatchPhaseStrict, schemaMatched: shortListed})
				}
				if ctx.Err() != nil {
					return false, nil, nil, false, lpErr
				}
			} else if lpAns != nil {
				return rd.miss(&matchDiag{phase: models.MatchPhaseExhausted, schemaMatched: shortListed, answered: lpAns})
			} else if lpRetry {
				return false, nil, nil, true, nil
			} else if lpServed != nil {
				noteServedAs(how, idVaried, false)
				return true, lpServed, nil, false, nil
			}
		}
		h.Logger.Debug("Performing fuzzy match for req buffer")
		isMatched, bestMatch, err = h.performFuzzyMatch(ctx, shortListed, input.body)
		if err != nil {
			return false, nil, nil, false, err
		}
	}
	if isMatched {
		if ce := h.Logger.Check(zap.DebugLevel, "fuzzy match found a matching mock"); ce != nil {
			ce.Write(zap.String("mock name", bestMatch.Name))
		}
		var (
			detected   map[string][]string
			emitNotice func(*zap.Logger)
		)
		if !headerTolerated && noiseEngine != nil && noiseEngine.DetectionEnabled() && !noiseEngine.StrictEnabled() {
			laxLearnN := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb)
			laxLearnN.noiseStrict = schemaNoiseStrict
			laxLearnN.noiseEngine = noiseEngine
			laxLearnN.userBodyNoiseRaw = userBodyNoise
			baseOpts, _, _ := httpDynamicValOptions(mockDb)
			detected, emitNotice = h.evaluateDynamicClaimLearnGuard(ctx, input, liveDestination(ctx, input), bestMatch, shortListed, mockDb, laxLearnN, baseOpts)
			if hasExcusedAbsentHeaderNamesForHTTP(ctx, mockDb, bestMatch, input, headerNoise) {
				detected = nil
				emitNotice = nil
			}
		}
		claimCtx := ctx
		if maskedBodySignIn && !provenswitch.On() && !integrations.ExactServing(mockDb) {
			claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
		}
		var (
			served  *models.Mock
			claimed bool
		)
		if len(detected) > 0 {
			checkClone := mocknoise.CloneWithLearnedNoise(bestMatch, detected)
			served, claimed, err = h.claimAutoLearned(claimCtx, input, bestMatch, checkClone, shortListed, mockDb, detected)
		} else {
			served, claimed, err = h.claim(claimCtx, bestMatch, mockDb, nil, nil)
		}
		if err != nil {
			return false, nil, nil, false, err
		}
		if !claimed {
			return false, nil, nil, true, nil
		}
		if emitNotice != nil {
			emitNotice(h.Logger)
		}
		recordServedAbsentExcusedForHTTP(ctx, mockDb, bestMatch, input, headerNoise, false)
		if headerTolerated {
			recordPass1ToleratedAbsentHeaders(ctx, how, mockDb, bestMatch, input, toleratedKeys)
		}
		// The closest of several recordings, none of which is the
		// call's outside noise (sameCall), is a guess between calls: it is
		// another call's recording, and the report names the body
		// fields it differs at (bodyFieldsDiffering). One recording
		// left is another call's, as the body-keys pass's one match
		// is, where a field only one of the two bodies holds is outside
		// noise (noteFieldsOnOneSide).
		noteServedAs(how, idVaried, len(sameCall) == 0 && len(shortListed) > 1)
		if how != nil && how.answer == models.AnswerClosestBody {
			how.fields = h.bodyFieldsDiffering(bestMatch, callBody.get(), userBodyNoise)
		}
		h.noteFieldsOnOneSide(how, bestMatch, callBody.get(), userBodyNoise)
		recordHTTPUnmatchedRedactedURLNotice(mockDb, input, served, urlRes)
		return true, served, nil, false, nil
	}
	return rd.miss(&matchDiag{phase: models.MatchPhaseExhausted, schemaMatched: shortListed})
}

// cursorPick advances a stateful dependency through its recorded responses. When
// stateful mocks are enabled and bestMatch is a cursor-consumption mock
// (ConsumeCursorSaturate), it gathers every schema-matched mock carrying the
// SAME request (method + URL + body), orders them by record time, and returns
// the cursor-th one so repeated identical requests get served 1,2,3,… and then
// saturate on the last. It returns a commit closure the caller must call once
// the response is actually served (after a successful claim), so a failed/
// retried match does not skip a recording; commit is nil when no cursoring
// applies. Returns bestMatch unchanged (commit nil) when stateful mocks are off,
// the store exposes no cursor, or there is only one recorded response for the
// request (the common case, where cursor == reuse — byte-identical to legacy).
// Under exact serving the walk is servedWalk's, over every recording of the
// request the store stages: answered, non-nil, is the call's miss (no
// recording) when each the walk holds has answered and the last can answer
// no more.
//
// Scope: the group is gathered by BYTE-EXACT request body, which covers stateful
// dependencies whose repeated requests are identical (a counter, a created-then-
// read row). A stateful request that carries a noisy/rotating field in its body
// (so the recordings are NOT byte-equal) is not grouped here and replays as the
// first recording; that case is handled by request→response correlation (masked
// grouping), tracked separately — see correlation-auto-replay. This is a known,
// documented limit, not a silent catch-all.
func (h *HTTP) cursorPick(bestMatch *models.Mock, schemaMatched []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks bool) (*models.Mock, func(), *answeredSequence) {
	return h.cursorPickFor(bestMatch, schemaMatched, own, mockDb, statefulMocks, exactMatchingFor(mockDb))
}

func (h *HTTP) cursorPickFor(bestMatch *models.Mock, schemaMatched []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks, variables bool) (*models.Mock, func(), *answeredSequence) {
	return h.cursorPickForOutside(bestMatch, schemaMatched, own, mockDb, statefulMocks, variables, nil)
}

func (h *HTTP) cursorPickForOutside(bestMatch *models.Mock, schemaMatched []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks, variables bool, outsidePool *outsidePoolEntry) (*models.Mock, func(), *answeredSequence) {
	if !statefulMocks || bestMatch == nil || bestMatch.TestModeInfo.Consume != models.ConsumeCursorSaturate {
		return bestMatch, nil, nil
	}
	if bestMatch.Spec.HTTPReq == nil {
		return bestMatch, nil, nil
	}
	sv, exact := integrations.SequenceViewOf(mockDb)
	cs, ok := mockDb.(integrations.MockCursor)
	if !ok && !exact {
		return bestMatch, nil, nil
	}
	bestPerson := h.cachedMockPerson(bestMatch)
	group, key, inBand := h.cursorGroup(bestMatch, bestPerson, schemaMatched, own, integrations.StartupCutoffOf(mockDb))
	if exact {
		// Under exact serving each recording carries its served mark in
		// the view's cursor, and the test's sequence is fixed by every
		// recording of the request the store stages, from the test's
		// recorded window on: a recording another call spent leaves the
		// group without moving the rest, which a position into the group
		// would skip, and without moving the window. One recording left
		// may be outside it, so even one is walked. Under the background
		// rules the background is walked on its own cursor over every
		// recording of it the store stages (statefulBand, bandWalk), as
		// the strict and variable passes walk it.
		band, bcs, bg, ofBand := statefulBand(bestMatch, group, own, mockDb, cs)
		var stagedOverride []*models.Mock
		if sv.Test == "" && outsidePool != nil && outsidePool.indexed {
			if method, path, parsed := fastIndexedRequest(bestMatch); parsed {
				stagedOverride = outsidePool.pathBucket(method, path)
			}
		}
		i, commit, answered := bandWalkStaged(band, bcs, bg, sv, mockDb, stagedOverride, func(m *models.Mock) bool {
			if h.cachedMockPerson(m) != bestPerson {
				return false
			}
			return sameCursorRequest(m, bestMatch) && inBand(m) && ofBand(m) && (!variables || !hasVariables(m))
		})
		if answered != nil {
			return nil, nil, answered
		}
		return band[i], commit, nil
	}
	if len(group) <= 1 {
		return bestMatch, nil, nil // single recording: nothing to advance through
	}
	idx := cs.MockCursorIndex(key, len(group))
	if idx < 0 || idx >= len(group) {
		return bestMatch, nil, nil
	}
	n := len(group)
	return group[idx], func() { cs.AdvanceMockCursor(key, idx, n) }, nil
}

// cursorPickSessionOnly advances a stateful explicit Mapping.Worker /
// Mapping.Startup session survivor through its own schema-matched survivor
// group via MockCursor without consulting SequenceView (so non-worker session
// recordings are never admitted during the Pass-1 absent-header fallback).
func (h *HTTP) cursorPickSessionOnly(bestMatch *models.Mock, schemaMatched []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks bool) (*models.Mock, func()) {
	if !statefulMocks || bestMatch == nil || bestMatch.Spec.HTTPReq == nil || bestMatch.TestModeInfo.Consume != models.ConsumeCursorSaturate {
		return bestMatch, nil
	}
	cs, ok := mockDb.(integrations.MockCursor)
	if !ok {
		return bestMatch, nil
	}
	bestPerson := h.cachedMockPerson(bestMatch)
	group, key, _ := h.cursorGroup(bestMatch, bestPerson, schemaMatched, own, integrations.StartupCutoffOf(mockDb))
	if len(group) <= 1 {
		return bestMatch, nil
	}
	idx := cs.MockCursorIndex(key, len(group))
	if idx < 0 || idx >= len(group) {
		return bestMatch, nil
	}
	n := len(group)
	return group[idx], func() { cs.AdvanceMockCursor(key, idx, n) }
}

// resolveGiantStrictCursor resolves stateful ConsumeCursorSaturate cursoring on
// a giant HTTP cohort (>4096) under KEPLOY_PROVEN=1 in O(1) RAM by streaming
// mergeHTTPGiantByReqTime (ReqTimestampMock order) so served resident mocks
// stay in their original recorded slot and cursoring never saturates at chunk #1.
func (h *HTTP) resolveGiantStrictCursor(ctx context.Context, input *req, live destination, sieve strictSieve, firstFit *models.Mock, perTestMocks []*models.Mock, exactWinKey string, filterStrictChunk func([]*models.Mock) []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, strict strictNoise) (*models.Mock, func(), *answeredSequence, error) {
	sv, exact := integrations.SequenceViewOf(mockDb)
	cs, hasCS := mockDb.(integrations.MockCursor)
	if !hasCS && !exact {
		return firstFit, nil, nil, nil
	}
	_, bcs, bg, ofBand := statefulBand(firstFit, []*models.Mock{firstFit}, own, mockDb, cs)
	matchesFit := func(m *models.Mock) bool {
		return m != nil && m.Spec.HTTPReq != nil &&
			m.TestModeInfo.Consume == models.ConsumeCursorSaturate &&
			ofBand(m) && sieve.mayBe(m) && sameLoginHeaderValues(m, firstFit, strict) && strictFitsMock(ctx, input, live, m, strict)
	}
	if exact {
		return streamExactSequenceWalk(mockDb, perTestMocks, []string{exactWinKey}, filterStrictChunk,
			func(ch []*models.Mock) ([]*models.Mock, error) {
				var out []*models.Mock
				for _, m := range ch {
					if m != nil && m.Spec.HTTPReq != nil && isOpenAtStop(m) == isOpenAtStop(firstFit) && !hasVariables(m) && matchesFit(m) {
						out = append(out, m)
					}
				}
				return out, nil
			},
			func(ch []*models.Mock) ([]*models.Mock, error) { return ch, nil },
			sv, bcs, bg, firstFit)
	}
	var (
		firstInOrder *models.Mock
		picked       *models.Mock
		lastMatch    *models.Mock
		commit       func()
	)
	strictCursorChunk := 32
	if httpCompareBypassFastPaths.Load() {
		strictCursorChunk = 2048
	}
	if err := mergeHTTPGiantByReqTime(mockDb, perTestMocks, []string{exactWinKey}, strictCursorChunk, func(raw []*models.Mock) bool {
		for _, m := range filterStrictChunk(raw) {
			if !matchesFit(m) {
				continue
			}
			if firstInOrder == nil {
				firstInOrder = m
			}
			lastMatch = m
			key := servedKeyFor(m, own != nil && own(m))
			switch idx := bcs.MockCursorIndex(key, 2); {
			case idx < 0:
				picked = firstInOrder
				return false
			case idx == 0:
				picked = m
				commit = func() { bcs.AdvanceMockCursor(key, 0, 2) }
				return false
			}
		}
		return true
	}); err != nil {
		return nil, nil, nil, err
	}
	if picked == nil {
		picked = lastMatch
	}
	if picked == nil {
		picked = firstFit
	}
	return picked, commit, nil, nil
}

// resolveGiantLaxCursor resolves stateful ConsumeCursorSaturate cursoring on a
// giant HTTP cohort (>4096) in O(1) RAM by streaming mergeHTTPGiantByReqTime
// (ReqTimestampMock order) so SortOrder-bumped resident mocks stay in their
// original recorded slot and cursor indices advance cleanly across all chunks
// up to the true cohort size.
func (h *HTTP) resolveGiantLaxCursor(ctx context.Context, input *req, best *models.Mock, perTestMocks []*models.Mock, streamKeys []string, filterChunk func([]*models.Mock) []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, headerNoise map[string][]string, urlNoise []string, dynID bool) (*models.Mock, func(), *answeredSequence, error) {
	sv, exact := integrations.SequenceViewOf(mockDb)
	cs, hasCS := mockDb.(integrations.MockCursor)
	if !hasCS && !exact {
		return best, nil, nil, nil
	}
	epochOK := startupBootEpochFilter(best, nil, own, integrations.StartupCutoffOf(mockDb))
	inBand := func(m *models.Mock) bool { return (own != nil && own(m)) || epochOK(m) }
	ownBand := true
	if best.TestModeInfo.Lifetime == models.LifetimePerTest && own != nil {
		ownBand = own(best)
		if ownBand {
			inBand = func(m *models.Mock) bool { return own(m) }
		} else {
			inBand = func(m *models.Mock) bool { return !own(m) && epochOK(m) }
		}
	}
	key, ok := models.StatefulSequenceKey(best)
	if !ok {
		key = cursorKey(string(best.Spec.HTTPReq.Method), best.Spec.HTTPReq.URL, best.Spec.HTTPReq.EffectiveBody())
	}
	if !ownBand {
		key = outsideWindowCursorPrefix + key
	}
	selectChunk := func(ch []*models.Mock, extra func(*models.Mock) bool) ([]*models.Mock, error) {
		var cand []*models.Mock
		for _, m := range ch {
			if sameCursorRequest(m, best) && inBand(m) && (extra == nil || extra(m)) {
				cand = append(cand, m)
			}
		}
		if len(cand) == 0 {
			return nil, nil
		}
		return h.SchemaMatch(ctx, input, cand, headerNoise, urlNoise, dynID)
	}
	if exact {
		_, bcs, bg, ofBand := statefulBand(best, []*models.Mock{best}, own, mockDb, cs)
		variables := exactMatchingForCtx(ctx, mockDb)
		return streamExactSequenceWalk(mockDb, perTestMocks, streamKeys, filterChunk,
			func(ch []*models.Mock) ([]*models.Mock, error) {
				var out []*models.Mock
				for _, m := range ch {
					if m != nil && m.Spec.HTTPReq != nil && isOpenAtStop(m) == isOpenAtStop(best) &&
						sameCursorRequest(m, best) && inBand(m) && ofBand(m) && (!variables || !hasVariables(m)) {
						out = append(out, m)
					}
				}
				return out, nil
			},
			func(ch []*models.Mock) ([]*models.Mock, error) {
				if len(ch) == 0 {
					return nil, nil
				}
				return h.SchemaMatch(ctx, input, ch, headerNoise, urlNoise, dynID)
			},
			sv, bcs, bg, best)
	}
	curVal := cs.MockCursorIndex(key, math.MaxInt)
	if curVal < 0 {
		return best, nil, nil, nil
	}
	var (
		target     *models.Mock
		lastMatch  *models.Mock
		totalCount int
		streamErr  error
	)
	laxCursorChunk := 32
	if httpCompareBypassFastPaths.Load() {
		laxCursorChunk = 2048
	}
	if err := mergeHTTPGiantByReqTime(mockDb, perTestMocks, streamKeys, laxCursorChunk, func(raw []*models.Mock) bool {
		ch := filterChunk(raw)
		if len(ch) == 0 {
			return true
		}
		sm, mErr := selectChunk(ch, nil)
		if mErr != nil {
			streamErr = mErr
			return false
		}
		for _, m := range sm {
			if totalCount == curVal {
				target = m
			}
			lastMatch = m
			totalCount++
			if totalCount >= curVal+2 {
				return false
			}
		}
		return true
	}); err != nil {
		return nil, nil, nil, err
	}
	if streamErr != nil {
		return nil, nil, nil, streamErr
	}
	if totalCount == 0 {
		return best, nil, nil, nil
	}
	if totalCount <= 1 {
		return lastMatch, nil, nil, nil
	}
	if target != nil {
		n := totalCount
		idx := curVal
		return target, func() { cs.AdvanceMockCursor(key, idx, n) }, nil, nil
	}
	return lastMatch, nil, nil, nil
}

// streamExactSequenceWalk performs an O(1)-RAM bandWalk + stagedGroup +
// SequenceView.Span + servedWalk over a giant HTTP cohort in recordedBefore
// order:
//   - Mirrors bandWalk's declaredMember (anyOf(live, sv.Declared) -> sv.Offers)
//     and worker-scope rule (allOf(live, sv.Worker) -> sv.Between + sv.Worker);
//   - Streams ALL staged recordings (spent or unoffered included) via
//     mergeHTTPGiantStagedByReqTime so Span [lo, hi) is fixed by every staged
//     member of the call, while testing liveness per member;
//   - Saturates on full[hi-1] ONLY when full[hi-1] is live; otherwise returns
//     *answeredSequence (MatchPhaseExhausted), matching servedWalk byte for byte.
func streamExactSequenceWalk(
	mockDb integrations.MockMemDb,
	perTestMocks []*models.Mock,
	keys []string,
	filterChunk func([]*models.Mock) []*models.Mock,
	selectStaged func([]*models.Mock) ([]*models.Mock, error),
	selectLive func([]*models.Mock) ([]*models.Mock, error),
	sv integrations.SequenceView,
	bcs integrations.MockCursor,
	bg bool,
	fallback *models.Mock,
) (*models.Mock, func(), *answeredSequence, error) {
	// Pre-index live per-test mocks (which come from exactView.unanswered(),
	// not from exactView.shows/FilterWindowChunk), filtering through selectLive
	// (SchemaMatch / strict check) so a non-matching per-test/worker recording
	// is never treated as live.
	ptCand := filterChunk(perTestMocks)
	if len(ptCand) > 0 {
		var ptErr error
		ptCand, ptErr = selectLive(ptCand)
		if ptErr != nil {
			return nil, nil, nil, ptErr
		}
	}
	perTestLive := make(map[string]*models.Mock, len(ptCand))
	for _, m := range ptCand {
		if m != nil && m.Name != "" {
			perTestLive[m.Name] = m
		}
	}
	chunkFilter, hasChunkFilter := mockDb.(integrations.WindowChunkFilter)

	// Step 1: When sv.Declared or sv.Worker is active, inspect the live band in
	// O(1) RAM to mirror bandWalk's anyOf(live, sv.Declared) and allOf(live, sv.Worker).
	var memberNarrow func(*models.Mock) bool
	seqProbeChunk := 32
	if httpCompareBypassFastPaths.Load() {
		seqProbeChunk = 2048
	}
	if (sv.Declared != nil && sv.Offers != nil) || (!bg && sv.Worker != nil) {
		hasDeclared := false
		allWorker := true
		liveCount := 0
		var probeErr error
		if err := mergeHTTPGiantByReqTime(mockDb, perTestMocks, keys, seqProbeChunk, func(raw []*models.Mock) bool {
			ch := filterChunk(raw)
			if len(ch) == 0 {
				return true
			}
			mems, mErr := selectStaged(ch)
			if mErr != nil {
				probeErr = mErr
				return false
			}
			liveMems, lErr := selectLive(mems)
			if lErr != nil {
				probeErr = lErr
				return false
			}
			for _, m := range liveMems {
				liveCount++
				if sv.Declared != nil && sv.Declared(m) {
					hasDeclared = true
				}
				if sv.Worker != nil && !sv.Worker(m) {
					allWorker = false
				}
			}
			if !allWorker && (sv.Declared == nil || hasDeclared) {
				return false
			}
			return true
		}); err != nil {
			return nil, nil, nil, err
		}
		if probeErr != nil {
			return nil, nil, nil, probeErr
		}
		if sv.Declared != nil && sv.Offers != nil && hasDeclared {
			offers := sv.Offers
			memberNarrow = offers
		}
		if bg {
			sv = integrations.SequenceView{Cursor: bcs, WorkerBand: sv.Test != ""}
		} else if sv.Worker != nil && liveCount > 0 && allWorker {
			worker := sv.Worker
			sv = integrations.SequenceView{Cursor: sv.Between, WorkerBand: sv.Test != ""}
			prev := memberNarrow
			if prev == nil {
				memberNarrow = worker
			} else {
				memberNarrow = func(m *models.Mock) bool { return worker(m) && prev(m) }
			}
		}
	} else if bg {
		sv = integrations.SequenceView{Cursor: bcs, WorkerBand: sv.Test != ""}
	}

	// Step 2: Walk ALL staged members (live, spent, and unoffered) in exact
	// recordedBefore order, computing Span [lo, hi) over full and picking the
	// first live unserved member in [lo, hi), else saturating on full[hi-1]
	// iff full[hi-1] is live, else returning *answeredSequence.
	windowed := sv.Test != "" && !sv.Start.IsZero()
	// Fast Phase 1 when no test window is active (!windowed && sv.Test == ""):
	// Span [lo, hi) is the entire staged list, so skipping already-served off-heap
	// mocks by metadata before decoding finds the exact same first live unserved
	// member in O(chunkSize) loads (32 mocks instead of 2,048-6,000) without
	// allocating large transient slices across concurrent callers. If every
	// member is already served, Phase 1 yields picked==nil and falls through to
	// the full walk below for exact saturation/exhaustion.
	if !windowed && sv.Test == "" && sv.Cursor != nil && !httpCompareBypassFastPaths.Load() {
		deferServed := func(name string) bool {
			return name != "" && sv.Cursor.MockCursorIndex("served\x00"+name, 2) > 0
		}
		var (
			fastPicked       *models.Mock
			fastCommitPicked func()
			fastStreamErr    error
		)
		if err := mergeHTTPGiantStagedByReqTimePartitioned(mockDb, perTestMocks, keys, seqProbeChunk, deferServed, func(raw []*models.Mock) bool {
			mems, mErr := selectStaged(raw)
			if mErr != nil {
				fastStreamErr = mErr
				return false
			}
			if memberNarrow != nil && len(mems) > 0 {
				narrowed := mems[:0]
				for _, m := range mems {
					if memberNarrow(m) {
						narrowed = append(narrowed, m)
					}
				}
				mems = narrowed
			}
			if len(mems) == 0 {
				return true
			}
			liveByName := make(map[string]*models.Mock, len(mems))
			var nonPT []*models.Mock
			for _, m := range mems {
				if lm, ok := perTestLive[m.Name]; ok {
					liveByName[m.Name] = lm
				} else {
					nonPT = append(nonPT, m)
				}
			}
			if len(nonPT) > 0 {
				if hasChunkFilter {
					nonPT = chunkFilter.FilterWindowChunk(nonPT)
				}
				if len(nonPT) > 0 {
					nonPT = filterChunk(nonPT)
				}
				if len(nonPT) > 0 {
					var lErr error
					nonPT, lErr = selectLive(nonPT)
					if lErr != nil {
						fastStreamErr = lErr
						return false
					}
					for _, lm := range nonPT {
						liveByName[lm.Name] = lm
					}
				}
			}
			for _, m := range mems {
				lm := liveByName[m.Name]
				if lm == nil {
					continue
				}
				key := servedKey(lm)
				switch idx := sv.Cursor.MockCursorIndex(key, 2); {
				case idx < 0:
					fastPicked = lm
					return false
				case idx == 0:
					fastPicked = lm
					fastCommitPicked = func() { sv.Cursor.AdvanceMockCursor(key, 0, 2) }
					return false
				}
			}
			return true
		}); err != nil {
			return nil, nil, nil, err
		}
		if fastStreamErr != nil {
			return nil, nil, nil, fastStreamErr
		}
		if fastPicked != nil {
			return fastPicked, fastCommitPicked, nil, nil
		}
	}
	var (
		firstFull          *models.Mock
		firstFullLive      *models.Mock
		lastBeforeFull     *models.Mock
		lastBeforeFullLive *models.Mock
		spanCount          int
		firstInSpan        *models.Mock
		firstLiveInSpan    *models.Mock
		lastInSpan         *models.Mock
		lastInSpanLive     *models.Mock
		picked             *models.Mock
		commitPicked       func()
		streamErr          error
	)
	seqWalkChunk := 64
	if httpCompareBypassFastPaths.Load() {
		seqWalkChunk = 2048
	}
	if err := mergeHTTPGiantStagedByReqTime(mockDb, perTestMocks, keys, seqWalkChunk, func(raw []*models.Mock) bool {
		mems, mErr := selectStaged(raw)
		if mErr != nil {
			streamErr = mErr
			return false
		}
		if memberNarrow != nil && len(mems) > 0 {
			narrowed := mems[:0]
			for _, m := range mems {
				if memberNarrow(m) {
					narrowed = append(narrowed, m)
				}
			}
			mems = narrowed
		}
		if len(mems) == 0 {
			return true
		}

		// Determine which members in this chunk are currently LIVE (offered + unspent).
		liveByName := make(map[string]*models.Mock, len(mems))
		var nonPT []*models.Mock
		for _, m := range mems {
			if lm, ok := perTestLive[m.Name]; ok {
				liveByName[m.Name] = lm
			} else {
				nonPT = append(nonPT, m)
			}
		}
		if len(nonPT) > 0 {
			if hasChunkFilter {
				nonPT = chunkFilter.FilterWindowChunk(nonPT)
			}
			if len(nonPT) > 0 {
				nonPT = filterChunk(nonPT)
			}
			if len(nonPT) > 0 {
				var lErr error
				nonPT, lErr = selectLive(nonPT)
				if lErr != nil {
					streamErr = lErr
					return false
				}
				for _, lm := range nonPT {
					liveByName[lm.Name] = lm
				}
			}
		}

		for _, m := range mems {
			lm := liveByName[m.Name]
			if firstFull == nil {
				firstFull = m
				firstFullLive = lm
			}
			if windowed {
				ts := m.Spec.ReqTimestampMock
				if ts.Before(sv.Start) {
					lastBeforeFull = m
					lastBeforeFullLive = lm
					continue
				}
				if !sv.End.IsZero() && ts.After(sv.End) {
					return false
				}
			}
			if spanCount == 0 {
				firstInSpan = m
			}
			spanCount++
			if firstLiveInSpan == nil && lm != nil {
				firstLiveInSpan = lm
			}
			lastInSpan = m
			lastInSpanLive = lm
			if picked == nil && lm != nil {
				if sv.Cursor == nil {
					picked = lm
					return false
				}
				key := servedKey(lm)
				switch idx := sv.Cursor.MockCursorIndex(key, 2); {
				case idx < 0:
					picked = lm
					return false
				case idx == 0:
					picked = lm
					commitPicked = func() { sv.Cursor.AdvanceMockCursor(key, 0, 2) }
					return false
				}
			}
		}
		return true
	}); err != nil {
		return nil, nil, nil, err
	}
	if streamErr != nil {
		return nil, nil, nil, streamErr
	}
	if picked != nil {
		return picked, commitPicked, nil, nil
	}

	var (
		held       int
		loMock     *models.Mock
		hiLast     *models.Mock
		hiLastLive *models.Mock
	)
	if spanCount > 0 {
		held = spanCount
		loMock = firstInSpan
		hiLast = lastInSpan
		hiLastLive = lastInSpanLive
	} else if lastBeforeFull != nil {
		held = 1
		loMock = lastBeforeFull
		hiLast = lastBeforeFull
		hiLastLive = lastBeforeFullLive
	} else if firstFull != nil {
		held = 1
		loMock = firstFull
		hiLast = firstFull
		hiLastLive = firstFullLive
	}
	if hiLastLive != nil {
		if spanCount == 0 && sv.Cursor != nil {
			key := servedKey(hiLastLive)
			if sv.Cursor.MockCursorIndex(key, 2) == 0 {
				return hiLastLive, func() { sv.Cursor.AdvanceMockCursor(key, 0, 2) }, nil, nil
			}
		}
		return hiLastLive, nil, nil, nil
	}
	if sv.WorkerBand && spanCount > 0 && firstLiveInSpan != nil && hiLast != nil &&
		models.ClassifyOutsideCall(hiLast) == models.OutsideCallWrite {
		return firstLiveInSpan, nil, nil, nil
	}
	if held > 0 || fallback == nil {
		a := &answeredSequence{test: sv.Test, held: held}
		if held > 0 && hiLast != nil {
			a.last, a.lastMock = hiLast.Name, hiLast
			w := sv.Test != "" && !sv.Start.IsZero() && !loMock.Spec.ReqTimestampMock.Before(sv.Start)
			a.inWindow = w && (sv.End.IsZero() || !loMock.Spec.ReqTimestampMock.After(sv.End))
			a.after = w && !a.inWindow
		}
		return nil, nil, a, nil
	}
	return fallback, nil, nil, nil
}

// servedPick picks, among a call's reusable recordings (in record order), the
// first not yet served, else the last (a call past them stays on it), and
// returns its index with the commit that marks it served once the call is
// answered (nil when it already is, or when the store keeps no cursor: then
// the first answers, as without the capability). A recording's mark is kept
// in the stateful cursor's store under its own key, so it is reset with the
// cursors and holds whichever other recordings a later call fits. The commit
// follows the peek of its own key, the last peek made (MockCursor).
func servedPick(group []*models.Mock, cs integrations.MockCursor) (int, func()) {
	return servedPickFor(group, cs, nil)
}

func servedPickFor(group []*models.Mock, cs integrations.MockCursor, own func(*models.Mock) bool) (int, func()) {
	for i, m := range group {
		key := servedKeyFor(m, own != nil && own(m))
		switch idx := cs.MockCursorIndex(key, 2); {
		case idx < 0:
			return 0, nil
		case idx == 0:
			return i, func() { cs.AdvanceMockCursor(key, 0, 2) }
		}
	}
	return len(group) - 1, nil
}

// servedWalk is servedPick under exact serving, over one view (sv). live
// are one request's recordings that can answer the call now, and full every
// recording of the request the store stages (stagedGroup: live and those
// spent or not offered), both in record order. Of full, the view's sequence
// walks those SequenceView.Span gives (in a test, the ones its recorded
// window holds; with none in it, the one in force when the test began),
// fixed whichever of them earlier calls spent: it answers the first of them
// that is live and not served in the view, else the last of them again,
// while it is live. When the last can answer no more (spent: one of the
// worker scope's answers at most one request in the windows of the staging;
// or not offered) the call is answered nothing (answered, the miss's reason), never
// a recording outside them: an earlier one again, which would take the
// sequence back, or another test's. The index is into live; the commit
// marks the answer served in the same view's cursor, whichever view is in
// force when it lands.
func servedWalk(live, full []*models.Mock, sv integrations.SequenceView) (int, func(), *answeredSequence) {
	at := make(map[string]int, len(live))
	for i, m := range live {
		at[m.Name] = i
	}
	lo, hi := sv.Span(len(full), func(i int) time.Time { return full[i].Spec.ReqTimestampMock })
	if sv.WorkerBand && hi > lo {
		if sv.Cursor == nil {
			for _, m := range full[lo:hi] {
				if i, ok := at[m.Name]; ok {
					return i, nil, nil
				}
			}
		} else {
			span := full[lo:hi]
			isWrite := models.ClassifyOutsideCall(span[len(span)-1]) == models.OutsideCallWrite
			used := func(k int) bool {
				return sv.Cursor.MockCursorIndex(servedKey(span[k]), 2) > 0
			}
			chosen := -1
			var commit func()
			models.VisitOutsideOrder(len(span), used, isWrite, true, func(k int) bool {
				m := span[k]
				i, ok := at[m.Name]
				if !ok {
					return false
				}
				key := servedKey(m)
				idx := sv.Cursor.MockCursorIndex(key, 2)
				chosen = i
				if idx == 0 {
					commit = func() { sv.Cursor.AdvanceMockCursor(key, 0, 2) }
				}
				return true
			})
			if chosen >= 0 {
				return chosen, commit, nil
			}
		}
	} else {
		for _, m := range full[lo:hi] {
			i, ok := at[m.Name]
			if !ok {
				continue // spent, or not offered
			}
			if sv.Cursor == nil {
				return i, nil, nil
			}
			key := servedKey(m)
			switch idx := sv.Cursor.MockCursorIndex(key, 2); {
			case idx < 0:
				return i, nil, nil
			case idx == 0:
				return i, func() { sv.Cursor.AdvanceMockCursor(key, 0, 2) }, nil
			}
		}
		if hi > lo {
			if i, ok := at[full[hi-1].Name]; ok {
				return i, nil, nil
			}
		}
	}
	a := &answeredSequence{test: sv.Test, held: hi - lo}
	if hi > lo {
		a.last, a.lastMock = full[hi-1].Name, full[hi-1]
		windowed := sv.Test != "" && !sv.Start.IsZero() && !full[lo].Spec.ReqTimestampMock.Before(sv.Start)
		a.inWindow = windowed && (sv.End.IsZero() || !full[lo].Spec.ReqTimestampMock.After(sv.End))
		a.after = windowed && !a.inWindow
	}
	return -1, nil, a
}

// stagedGroup is live (one call's recordings that can answer it now, in
// record order) with every other recording the store stages that is the
// call's too (member), spent or not offered, in record order (recordedBefore):
// exact serving spends a recording without taking it out of its tree
// (stagedOf), so the set a test's sequence walks (servedWalk) is fixed by
// what the test recorded, whichever of it earlier calls spent. Only their
// names and record times are read: none of them is handed out. member nil
// reads none.
func stagedGroup(mockDb integrations.MockMemDb, live []*models.Mock, member func(*models.Mock) bool) []*models.Mock {
	return stagedGroupURL(mockDb, live, nil, false, member)
}

func stagedGroupURL(mockDb integrations.MockMemDb, live []*models.Mock, urlNoise []*regexp.Regexp, exactPathStaged bool, member func(*models.Mock) bool) []*models.Mock {
	if exactPathStaged {
		if bucket, ok := stagedCandidatesForGroup(mockDb, live, urlNoise); ok {
			if slices.Equal(live, bucket) {
				return live
			}
			return stagedGroupFrom(bucket, live, member)
		}
	}
	return stagedGroupFrom(stagedOf(mockDb), live, member)
}

func stagedGroupFrom(staged, live []*models.Mock, member func(*models.Mock) bool) []*models.Mock {
	out := append(make([]*models.Mock, 0, len(live)), live...)
	if member == nil {
		return out
	}
	seen := make(map[string]bool, len(live))
	for _, m := range live {
		seen[m.Name] = true
	}
	wantOpenAtStop := len(live) > 0 && isOpenAtStop(live[0])
	wantRefused := len(live) > 0 && isExpectContinueRefused(live[0])
	for _, m := range staged {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || isOpenAtStop(m) != wantOpenAtStop || isExpectContinueRefused(m) != wantRefused || seen[m.Name] || !member(m) {
			continue
		}
		seen[m.Name] = true
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool { return recordedBefore(out[i], out[j]) })
	return out
}

// answeredSequence is a stateful walk's miss under exact serving
// (servedWalk): every recording of the call the walk holds has answered, and
// the last of them can answer no more.
type answeredSequence struct {
	test     string // the open test, "" between tests
	last     string // the last recording the walk holds
	held     int    // how many it holds
	inWindow bool   // whether they are the test's recorded window's
	after    bool   // whether it is the first recorded after the window (none in or before it)

	// lastMock is the last itself: the miss redacts the places it redacted.
	lastMock *models.Mock
}

// why is the miss's reason. It names recordings, never a value.
func (a *answeredSequence) why() string {
	switch {
	case a.test == "":
		return fmt.Sprintf("each of the %d recordings of this call has answered, and the last, %s, can answer no more (each answers once in the replay)", a.held, a.last)
	case a.inWindow:
		return fmt.Sprintf("test %s recorded this call %d time(s) in its recorded window; each has answered, and the last, %s, can answer no more (it answers once in the replay)", a.test, a.held, a.last)
	case a.after:
		return fmt.Sprintf("test %s recorded no such call in or before its recorded window; the first recorded after it, %s, has answered and can answer no more (it answers once in the replay)", a.test, a.last)
	default:
		return fmt.Sprintf("test %s recorded no such call in its recorded window; the recording in force when it began, %s, has answered and can answer no more (it answers once in the replay)", a.test, a.last)
	}
}

// next is the miss's next step.
func (a *answeredSequence) next() string {
	return fmt.Sprintf("The application made this call more times than the recording holds. If it should, record again with '%s' so the recording holds every call; keploy never answers it with a recording of another moment.", mismatch.RecordCommand())
}

// servedKey is the stateful cursor store's key of m's served mark, apart from
// every request's cursor key (cursorKey). A recording's name is unique in its
// test set, whose staging resets the store.
func servedKey(m *models.Mock) string {
	return "served\x00" + m.Name
}

// servedKeyFor returns the stateful cursor store's key of m's served mark.
// For per-test recordings owned by the open test, prefix with
// models.PerTestServedKey so MockManager.resetPerTestCursors clears the mark
// whenever a test is staged again (e.g. A, B, A again starts from a1, a2).
// Reusable and unowned startup-band recordings keep "served\x00"+m.Name so
// their sequence continues across test stagings.
func servedKeyFor(m *models.Mock, owned bool) string {
	base := servedKey(m)
	if owned && m != nil && m.TestModeInfo.Lifetime == models.LifetimePerTest {
		return models.PerTestServedKey(base)
	}
	return base
}

// isStartupBootCandidate reports whether m belongs to the pre-first-test
// startup window (or any recording when no startup cutoff is seeded).
func isStartupBootCandidate(m *models.Mock, startupCutoff time.Time) bool {
	if m == nil {
		return false
	}
	if startupCutoff.IsZero() {
		return true
	}
	return !m.Spec.ReqTimestampMock.IsZero() && m.Spec.ReqTimestampMock.Before(startupCutoff)
}

// preferLatestStartupBoot orders matched non-owned startup candidates by
// descending recorded boot epoch (models.BootEpochOf) across tiers and
// lifetimes (for example, a boot-1 recording reclassed to LifetimeSession in
// the unfiltered tier ahead of a boot-0 LifetimePerTest recording in the
// startup tier), while keeping owned open-test recordings first and
// post-cutoff session recordings after pre-cutoff startup recordings.
// Zero-allocation fast path when no non-owned startup candidate has a
// non-zero boot epoch.
func preferLatestStartupBoot(candidates []*models.Mock, own func(*models.Mock) bool, startupCutoff time.Time) []*models.Mock {
	if len(candidates) <= 1 {
		return candidates
	}
	hasMultiBoot := false
	for _, m := range candidates {
		if own != nil && own(m) {
			continue
		}
		if isStartupBootCandidate(m, startupCutoff) && models.BootEpochOf(m) > 0 {
			hasMultiBoot = true
			break
		}
	}
	if !hasMultiBoot {
		return candidates
	}
	out := make([]*models.Mock, len(candidates))
	copy(out, candidates)
	sort.SliceStable(out, func(i, j int) bool {
		mi, mj := out[i], out[j]
		ownI := own != nil && own(mi)
		ownJ := own != nil && own(mj)
		if ownI != ownJ {
			return ownI
		}
		if ownI {
			return false
		}
		preI := isStartupBootCandidate(mi, startupCutoff)
		preJ := isStartupBootCandidate(mj, startupCutoff)
		if preI != preJ {
			return preI
		}
		if !preI {
			return false
		}
		ei, ej := models.BootEpochOf(mi), models.BootEpochOf(mj)
		if ei != ej {
			return ei > ej
		}
		return false
	})
	return out
}

// betterStartupBootCandidate reports whether cand should replace cur when
// streaming candidates across chunks: owned open-test recordings beat
// non-owned, pre-cutoff startup recordings beat post-cutoff, and higher
// pre-cutoff boot epochs beat earlier boots (preserving the first candidate on
// ties).
func betterStartupBootCandidate(cur, cand *models.Mock, own func(*models.Mock) bool, startupCutoff time.Time) bool {
	if cand == nil {
		return false
	}
	if cur == nil {
		return true
	}
	ownCur := own != nil && own(cur)
	ownCand := own != nil && own(cand)
	if ownCur != ownCand {
		return ownCand
	}
	if ownCur {
		return false
	}
	preCur := isStartupBootCandidate(cur, startupCutoff)
	preCand := isStartupBootCandidate(cand, startupCutoff)
	if preCur != preCand {
		return preCand
	}
	if preCur {
		return models.BootEpochOf(cand) > models.BootEpochOf(cur)
	}
	return false
}

// giantFitFinal reports whether best is already a final winner for giant-cohort
// streaming so the caller can stop reading further off-heap chunks immediately.
// When no eligible pre-cutoff recording for the cohort carries boot_epoch > 0
// (maxBootKnown && maxBootEpoch <= 0), single-boot, legacy, and post-cutoff-
// only recordings stop at the first fit. When eligible multi-boot recordings
// exist, streaming stops once best is owned by the open test, is post-cutoff
// (non-zero cutoff), or already has BootEpochOf(best) >= maxBootEpoch.
func giantFitFinal(best *models.Mock, own func(*models.Mock) bool, startupCutoff time.Time, maxBootEpoch int, maxBootKnown bool) bool {
	if best == nil {
		return false
	}
	if maxBootKnown && maxBootEpoch <= 0 {
		return true
	}
	if (own != nil && own(best)) || (!startupCutoff.IsZero() && !isStartupBootCandidate(best, startupCutoff)) {
		return true
	}
	return maxBootKnown && models.BootEpochOf(best) >= maxBootEpoch
}

// startupBootEpochFilter returns a predicate that excludes earlier-boot
// pre-cutoff startup mocks from stateful cursor groups while always keeping
// post-cutoff session mocks (regardless of their boot epoch, e.g. untagged or
// mid-test restart recordings).
func startupBootEpochFilter(first *models.Mock, group []*models.Mock, own func(*models.Mock) bool, startupCutoff time.Time) func(*models.Mock) bool {
	wantEpoch := models.BootEpochOf(first)
	if !isStartupBootCandidate(first, startupCutoff) {
		wantEpoch = 0
		for _, m := range group {
			if (own == nil || !own(m)) && isStartupBootCandidate(m, startupCutoff) {
				if ep := models.BootEpochOf(m); ep > wantEpoch {
					wantEpoch = ep
				}
			}
		}
	}
	return func(m *models.Mock) bool {
		if !startupCutoff.IsZero() && !isStartupBootCandidate(m, startupCutoff) {
			return true
		}
		return models.BootEpochOf(m) == wantEpoch
	}
}

// cursorGroup returns the recordings of schemaMatched that are bestMatch's
// request for the stateful cursor, in record order, the cursor's key, and
// whether a recording is of the group's band (inBand).
//
// A per-test recording's group is drawn from one band: the open test's own
// recordings (own, openTestOwner), whose cursor starts over each time a test
// is staged; or else the recordings no open test owns, the startup band
// (calls the app made before the first test), those mapped to no test and,
// with no test open, every test's: their cursor runs across stagings. A
// test's call is never answered with the startup band's recording ahead of
// its own.
func (h *HTTP) cursorGroup(bestMatch *models.Mock, bestPerson string, schemaMatched []*models.Mock, own func(*models.Mock) bool, startupCutoff time.Time) ([]*models.Mock, string, func(*models.Mock) bool) {
	epochOK := startupBootEpochFilter(bestMatch, schemaMatched, own, startupCutoff)
	inBand := func(m *models.Mock) bool { return (own != nil && own(m)) || epochOK(m) }
	ownBand := true
	if bestMatch.TestModeInfo.Lifetime == models.LifetimePerTest {
		ownBand = own(bestMatch)
		if ownBand {
			inBand = func(m *models.Mock) bool { return own(m) }
		} else {
			inBand = func(m *models.Mock) bool { return !own(m) && epochOK(m) }
		}
	}
	group := make([]*models.Mock, 0, 4)
	for _, m := range schemaMatched {
		if h.cachedMockPerson(m) != bestPerson {
			continue
		}
		if sameCursorRequest(m, bestMatch) && inBand(m) {
			group = append(group, m)
		}
	}
	sort.SliceStable(group, func(i, j int) bool { return recordedBefore(group[i], group[j]) })
	// The sequence's identity (models.StatefulSequenceKey), shared with what
	// removes mocks: a per-test sequence's cursor starts over each time a
	// test is staged.
	key, ok := models.StatefulSequenceKey(bestMatch)
	if !ok {
		key = cursorKey(string(bestMatch.Spec.HTTPReq.Method), bestMatch.Spec.HTTPReq.URL, bestMatch.Spec.HTTPReq.EffectiveBody())
	}
	if bestPerson != "" {
		key += "\x00p:" + bestPerson
	}
	if !ownBand {
		// No open test's own: a sequence of its own, which a staging does
		// not start over.
		key = outsideWindowCursorPrefix + key
	}
	return group, key, inBand
}

// outsideWindowCursorPrefix keys the cursor of per-test recordings no open
// test owns (cursorGroup), apart from the test's own.
const outsideWindowCursorPrefix = "outsideWindow" + "\x00"

// sameCursorRequest reports whether m is a recording of want's request for the
// stateful cursor: both ConsumeCursorSaturate and of the same lifetime, with
// the same method, URL and body. Method+URL matter because the auto-dynamic
// URL pass can schema-match recordings of DIFFERENT endpoints that share a
// body; grouping those would cursor across unrelated resources. The lifetime
// keeps a test's own recordings (per-test) apart from reusable ones, so its
// sequence never runs into, or saturates on, a recording it may not be served
// alone.
func sameCursorRequest(m, want *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil || want == nil || want.Spec.HTTPReq == nil {
		return false
	}
	return m.TestModeInfo.Consume == models.ConsumeCursorSaturate &&
		m.TestModeInfo.Consume == want.TestModeInfo.Consume &&
		m.TestModeInfo.Lifetime == want.TestModeInfo.Lifetime &&
		isOpenAtStop(m) == isOpenAtStop(want) &&
		isExpectContinueRefused(m) == isExpectContinueRefused(want) &&
		m.Spec.HTTPReq.Method == want.Spec.HTTPReq.Method &&
		m.Spec.HTTPReq.URL == want.Spec.HTTPReq.URL &&
		m.Spec.HTTPReq.EffectiveBody() == want.Spec.HTTPReq.EffectiveBody()
}

// servedBefore orders two recordings the open test may be answered with. When
// either is shared with a test whose request was open beside it
// (TestModeInfo.Concurrent), the place each has in the open test's view decides:
// its own first, then the shared ones in the order the overlap plan offers them.
// Recorded order would hand a test its neighbour's recording whenever the test
// that opened first made its call second. With no shared one it is
// recordedBefore.
func servedBefore(a, b *models.Mock) bool {
	if a.TestModeInfo.Concurrent || b.TestModeInfo.Concurrent {
		if a.TestModeInfo.ID != b.TestModeInfo.ID {
			return a.TestModeInfo.ID < b.TestModeInfo.ID
		}
	}
	return recordedBefore(a, b)
}

// recordedBefore orders recordings as they were recorded: the request
// timestamp is stable across replay (SortOrder is mutated on every match, so
// it cannot be used); the number mockdb gave each as it wrote it
// (models.CompareRecordedNumbers) breaks a tie, the order of the reads of
// one write (an HTTP/1.1 pipeline), and ID then Name break the ties left.
// The number comes before ID, which a tier stamps from its own slice and the
// startup tier not at all.
func recordedBefore(a, b *models.Mock) bool {
	ta, tb := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
	if !ta.Equal(tb) {
		return ta.Before(tb)
	}
	if c := models.CompareRecordedNumbers(a.Name, b.Name); c != 0 {
		return c < 0
	}
	if a.TestModeInfo.ID != b.TestModeInfo.ID {
		return a.TestModeInfo.ID < b.TestModeInfo.ID
	}
	return a.Name < b.Name
}

// cursorKey builds a stable per-request key so repeated identical requests share
// one cursor. Method + URL + a hash of the request body is enough: the group is
// gathered by the same method/URL/body, so the key must agree with it. It is
// models.HTTPSequenceKey, the request part of models.StatefulSequenceKey,
// which the mock prune also keys on.
func cursorKey(method, url, body string) string {
	return models.HTTPSequenceKey(method, url, body)
}

// FilterHTTPMocks Filter mocks to only HTTP mocks
func FilterHTTPMocks(mocks []*models.Mock) []*models.Mock {
	var httpMocks []*models.Mock
	for _, mock := range mocks {
		if mock.Kind != models.Kind(models.HTTP) {
			continue
		}
		httpMocks = append(httpMocks, mock)
	}
	return httpMocks
}

// MatchBodyType Body type match check (content type matching)
func (h *HTTP) MatchBodyType(mockBody string, reqBody []byte) bool {
	if mockBody == "" && len(reqBody) == 0 {
		return true
	}
	var mockBytes []byte
	if len(mockBody) > 0 {
		mockBytes = unsafe.Slice(unsafe.StringData(mockBody), len(mockBody))
	}
	if bytes.Equal(mockBytes, reqBody) {
		return true
	}
	mockBodyType := pkg.GuessContentType(mockBytes)
	reqBodyType := pkg.GuessContentType(reqBody)
	if ce := h.Logger.Check(zap.DebugLevel, "mock body type"); ce != nil {
		ce.Write(zap.Any("mock body type", mockBodyType), zap.Any("req body type", reqBodyType))
	}
	return mockBodyType == reqBodyType
}

// matchMockBodyType compares mock's recorded body type with reqBody while
// short-circuiting on byte-identical bodies (zero copy, zero parse), caching
// mock's guessed BodyType in recordedBodyTypes, and guessing reqBody at most
// once per SchemaMatch call.
func (h *HTTP) matchMockBodyType(mock *models.Mock, reqBody []byte, reqBodyType *models.BodyType, reqBodyTypeRead *bool) bool {
	mockBytes := recordedBody(mock.Spec.HTTPReq)
	if len(mockBytes) == 0 && len(reqBody) == 0 {
		return true
	}
	if bytes.Equal(mockBytes, reqBody) {
		return true
	}
	mockBodyType := recordedBodyType(mock)
	if !*reqBodyTypeRead {
		*reqBodyType = pkg.GuessContentType(reqBody)
		*reqBodyTypeRead = true
	}
	if ce := h.Logger.Check(zap.DebugLevel, "mock body type"); ce != nil {
		ce.Write(zap.Any("mock body type", mockBodyType), zap.Any("req body type", *reqBodyType))
	}
	return mockBodyType == *reqBodyType
}

// recordedPaths memoises the path of each recorded request URL. SchemaMatch
// checks every mock of the pool on every proxied call, and parsing the mock's
// URL was the largest share of that (49% of agent CPU at a pool of 10k
// mocks: about 0.75 us and 7 allocations per mock, every call). The URL of a
// recording does not change and parseRecordedURL is a pure function of it, so each
// URL is parsed once and its path (or that it does not parse) is read back.
// Keyed by the URL string, not the mock, so it holds no mock alive; bounded
// by recordedPathsCap entries, emptied when full (the URLs of the pool in use
// are then parsed again, once each).
var recordedPaths struct {
	m sync.Map     // recorded URL -> recordedPath
	n atomic.Int64 // entries stored since the last empty
}

// recordedPath is parseRecordedURL(URL).Path of a recorded URL; ok is false when the
// URL does not parse, which matches no request path.
type recordedPath struct {
	path string
	ok   bool
}

const recordedPathsCap = 1 << 16

// recordedPathParses counts parseRecordedURL calls of recorded URLs; the rows read it.
var recordedPathParses atomic.Int64

// recordedURLPath returns parseRecordedURL(mockURL).Path, and false when it does not
// parse, parsing each URL once.
func recordedURLPath(mockURL string) (string, bool) {
	if v, ok := recordedPaths.m.Load(mockURL); ok {
		p := v.(*recordedPath)
		return p.path, p.ok
	}
	recordedPathParses.Add(1)
	// A copy, so the memo keeps no larger buffer the URL may sit in alive.
	key := strings.Clone(mockURL)
	p := &recordedPath{}
	if parsed, err := parseRecordedURL(key); err == nil {
		p.path, p.ok = parsed.Path, true
	}
	if recordedPaths.n.Add(1) > recordedPathsCap {
		recordedPaths.m.Clear()
		recordedPaths.n.Store(1)
	}
	recordedPaths.m.Store(key, p)
	return p.path, p.ok
}

func (h *HTTP) MatchURLPath(mockURL, reqPath string, urlNoise []string, autoDynamic bool) bool {
	return h.matchURLPathCtx(context.Background(), mockURL, reqPath, urlNoise, autoDynamic)
}

func (h *HTTP) matchURLPathCtx(ctx context.Context, mockURL, reqPath string, urlNoise []string, autoDynamic bool) bool {
	return h.matchURLPathWithNoise(ctx, mockURL, reqPath, urlNoise, nil, autoDynamic)
}

func (h *HTTP) matchURLPathWithNoise(ctx context.Context, mockURL, reqPath string, urlNoise, mockNoise []string, autoDynamic bool) bool {
	return h.matchURLPathWithRawNoise(ctx, mockURL, reqPath, reqPath, urlNoise, mockNoise, autoDynamic)
}

func (h *HTTP) matchURLPathWithRawNoise(ctx context.Context, mockURL, reqPath, liveRawPath string, urlNoise, mockNoise []string, autoDynamic bool) bool {
	return h.matchURLPathWithRawNoiseOpts(ctx, mockURL, reqPath, liveRawPath, urlNoise, mockNoise, autoDynamic, dynamicval.Options{})
}

func (h *HTTP) matchURLPathWithRawNoiseOpts(ctx context.Context, mockURL, reqPath, liveRawPath string, urlNoise, mockNoise []string, autoDynamic bool, dynOpts dynamicval.Options) bool {
	mockPath, ok := recordedURLPath(mockURL)
	if !ok {
		return false
	}
	if ce := h.Logger.Check(zap.DebugLevel, "parsed URL"); ce != nil {
		// Both paths in their shape: a segment of either can hold a token
		// (a reset link's, a signed URL's), the recording's as much as the
		// call's. No path tag: no method is at hand, and a tag of a path
		// alone is one no console or report line prints (models.PathTag).
		ce.Write(zap.Any("parsed URL", utils.URLPathShape(&url.URL{Path: mockPath})), zap.Any("req path", utils.URLPathShape(&url.URL{Path: reqPath})))
	}
	if mockPath == reqPath {
		return true
	}
	if _, matched := envrewrite.MatchValue(ctx, mockPath, reqPath); matched {
		return true
	}
	// URL-path noise (test.globalNoise.url): the only request field keploy
	// matched by EXACT value with no noise hook — so a non-deterministic path
	// segment (an id / uuid / timestamp / object key that changes every run,
	// e.g. S3 PutObject receipts/<user>/<uuid>.txt) rejected the recorded mock
	// and produced a "no matching mock -> 502" on replay. Bring the URL path in
	// line with the key+noise model used for headers/body: replace every
	// configured noise pattern with a placeholder in BOTH the mock path and the
	// live request path, then compare. A variable segment thus matches while the
	// rest of the path stays strict. No url noise configured => exact match as
	// before (fully backward compatible).
	//
	// SCOPE PATTERNS TO THEIR PATH CONTEXT. A pattern is applied as a substring
	// replace over the whole path, so a BARE value pattern over-matches: "[0-9]+"
	// wildcards EVERY numeric run — a /users/55 id, a sibling /orders/100 id, and
	// even the "1" inside /v1 — which can collapse distinct calls onto one mock.
	// Anchor it to the surrounding path instead:
	//   "/users/[0-9]+"  -> wildcards only the user-id segment; /orders/100 and
	//                       /v1 stay strict, so a different order or version still
	//                       does NOT match.
	// UUIDs/hashes are specific enough to use unanchored. Whole-path substring
	// replacement is deliberate — it is what lets a partial-segment key like
	// "<uuid>.txt" match; the trade-off is that bare value patterns need
	// anchoring (see TestMatchURLPath_NumericIDScoping).
	if len(urlNoise) > 0 {
		noiseRes := compileURLNoise(h.Logger, urlNoise)
		if maskURLNoise(mockPath, noiseRes) == maskURLNoise(reqPath, noiseRes) {
			return true
		}
	}
	// A path segment redacted by the secret obfuscator is listed in Mock.Noise
	// as an exact regex. Match segment-by-segment so non-redacted segments
	// remain strict while redacted segments still match on replay.
	if len(mockNoise) > 0 && pathMatchesModuloRedactedRaw(rawURLPathOnly(mockURL), mockPath, reqPath, liveRawPath, urlNoise, mockNoise, h.Logger) {
		return true
	}
	// Auto-detected dynamic segments — the zero-config DEFAULT. Used only as a
	// fallback (autoDynamic is set on the second matching pass, after an exact +
	// url-noise pass found nothing), so deterministic and genuinely-distinct calls
	// are never relaxed. A differing segment is wildcarded only when it looks like
	// a machine id on BOTH sides (see looksDynamicSegment) and every other segment
	// is identical — so a non-deterministic id (numeric/uuid/hash/long token)
	// matches without any config, while a different resource still does not.
	// Disable via OutgoingOptions.DisableAutoURLDynamic. The url-noise config above
	// covers corner cases the heuristic intentionally leaves alone (e.g. a
	// word-like variable slug).
	if autoDynamic && pathMatchesModuloDynamicSegmentsWithOpts(mockPath, reqPath, dynOpts) {
		return true
	}
	return false
}

// pathMatchesModuloDynamicSegments reports whether mockPath and reqPath are
// identical except for one or more segments that look like machine-generated ids
// on both sides. Same segment count is required, and every non-id segment must be
// exactly equal, so it relaxes only the id-shaped positions.
func pathMatchesModuloDynamicSegments(mockPath, reqPath string) bool {
	return pathMatchesModuloDynamicSegmentsWithOpts(mockPath, reqPath, dynamicval.Options{})
}

func pathMatchesModuloDynamicSegmentsWithOpts(mockPath, reqPath string, dynOpts dynamicval.Options) bool {
	ms := strings.Split(mockPath, "/")
	rs := strings.Split(reqPath, "/")
	if len(ms) != len(rs) {
		return false
	}
	differed := false
	for i := range ms {
		if ms[i] == rs[i] {
			continue
		}
		if norm := normalizeDatedPathSegment(ms[i]); norm != "" && norm == normalizeDatedPathSegment(rs[i]) {
			if !dynOpts.RecordedAt.IsZero() && !dynOpts.Now.IsZero() {
				if v, isCal := matchHTTPDatedPathSegment(ms[i], rs[i], dynOpts); isCal {
					if v != dynamicval.VerdictDifferent {
						differed = true
						continue
					}
					// Fall through to urlSegmentTypeClass below so long dated
					// export filenames (>=16-char token) and bare numeric IDs
					// looking like YYYYMM (digits) still match like released
					// behavior, while short calendar dates stay refused.
				}
			} else {
				differed = true
				continue
			}
		}
		if !dynOpts.RecordedAt.IsZero() && !dynOpts.Now.IsZero() {
			if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(ms[i], rs[i], dynOpts); isDated {
				if dv == dynamicval.VerdictDifferent {
					return false
				}
				differed = true
				continue
			}
			if !isClockDateOrTimePair(ms[i], dynOpts.RecordedAt, rs[i], dynOpts.Now) &&
				isOutsidePlainNumberedID(ms[i]) && isOutsidePlainNumberedID(rs[i]) {
				return false
			}
		}
		// Relax a differing segment only when BOTH sides are the SAME dynamic
		// type-class — so /users/123 matches /users/456 (digits) but NOT
		// /users/<uuid>: a segment that changed TYPE is a different resource, not
		// the same id drifting. Was "both look dynamic (any shape)", which let a
		// numeric id match a uuid/hash and collapse distinct calls onto one mock.
		//
		// The class is derived from each value's characters, so it is a proxy for
		// "same id type", not a guarantee: a short (~16-char) hex-alphabet id that
		// is coincidentally all-decimal on one side can class differently (digits
		// vs hex) and false-reject. That is the loud, safe direction (a replay
		// "mock missed" you can see), traded against the silent false-accept — the
		// wrong mock served — that the old any-shape relax allowed. Longer
		// hashes/uuids/nanoids are not realistically affected.
		if c := urlSegmentTypeClass(ms[i]); c != "" && c == urlSegmentTypeClass(rs[i]) {
			differed = true
			continue
		}
		return false // a non-id segment, or a type change, -> genuinely different path
	}
	return differed
}

// pathMatchesModuloRedactedRaw preserves raw percent-encoded path boundaries
// (such as %2F) before segment splitting when either raw path contains '%'.
func pathMatchesModuloRedactedRaw(mockRawPath, mockPath, reqPath, liveRawPath string, urlNoise, mockNoise []string, logger *zap.Logger) bool {
	if len(mockNoise) == 0 || !hasURLRedaction() {
		return false
	}
	if strings.IndexByte(mockRawPath, '%') >= 0 || strings.IndexByte(liveRawPath, '%') >= 0 {
		var noiseRes []*regexp.Regexp
		if len(urlNoise) > 0 {
			noiseRes = compileURLNoise(logger, urlNoise)
		}
		slots, ok := pathSegmentsMatchRedacted(mockRawPath, liveRawPath, noiseRes, mockNoise)
		return ok && slots > 0
	}
	return pathMatchesModuloRedacted(mockPath, reqPath, urlNoise, mockNoise, logger)
}

// pathMatchesModuloRedacted reports whether mockPath and reqPath match after
// applying any configured urlNoise to the whole paths and verifying every
// differing segment via the registered URLRedaction callback against an exact
// anchored literal in mockNoise. Fails closed when no callback is registered.
func pathMatchesModuloRedacted(mockPath, reqPath string, urlNoise, mockNoise []string, logger *zap.Logger) bool {
	if len(mockNoise) == 0 || !hasURLRedaction() {
		return false
	}
	maskedMock, maskedReq := mockPath, reqPath
	if len(urlNoise) > 0 {
		noiseRes := compileURLNoise(logger, urlNoise)
		maskedMock = maskURLNoise(mockPath, noiseRes)
		maskedReq = maskURLNoise(reqPath, noiseRes)
	}
	ms := strings.Split(maskedMock, "/")
	rs := strings.Split(maskedReq, "/")
	if len(ms) != len(rs) {
		return false
	}
	rawMS := strings.Split(mockPath, "/")
	rawRS := strings.Split(reqPath, "/")
	alignedRaw := len(rawMS) == len(ms) && len(rawRS) == len(rs)
	site := URLRedactionSite{Kind: URLRedactionPathSegment}
	redactedAny := false
	for i := range ms {
		if ms[i] == rs[i] {
			continue
		}
		if rs[i] == "" || (alignedRaw && rawRS[i] == "") {
			return false
		}
		if redactedURLValueMatches(mockNoise, site, ms[i], rs[i]) ||
			(alignedRaw && redactedURLValueMatches(mockNoise, site, rawMS[i], rawRS[i])) {
			redactedAny = true
			continue
		}
		return false
	}
	return redactedAny
}

// queryValuesMatchModuloRedacted reports whether recVals and liveVals have the
// same cardinality and match as multisets when allowing exact anchored-literal
// entries in mockNoise to match non-empty live values verified by the
// registered URLRedaction callback at Site{Kind: URLRedactionQueryParam, Name: key}.
func queryValuesMatchModuloRedacted(key string, recVals, liveVals []string, noiseRes []*regexp.Regexp, mockNoise []string) bool {
	if len(mockNoise) == 0 || !hasURLRedaction() || len(recVals) != len(liveVals) || len(recVals) == 0 {
		return false
	}
	site := URLRedactionSite{Kind: URLRedactionQueryParam, Name: key}
	if len(recVals) == 1 {
		return redactedURLValueMatches(mockNoise, site, recVals[0], liveVals[0])
	}
	f := urlRedaction.Load()
	if f == nil {
		return false
	}
	// First pair exact (or urlNoise-masked) literals one-to-one so unredacted
	// values and live values already equal to recorded stand-ins consume first.
	liveCounts := make(map[string]int, len(liveVals))
	for _, lv := range liveVals {
		liveCounts[maskURLNoise(lv, noiseRes)]++
	}
	var remRec []string
	for _, rv := range recVals {
		mrv := maskURLNoise(rv, noiseRes)
		if liveCounts[mrv] > 0 {
			liveCounts[mrv]--
			continue
		}
		if !noiseHasURLLiteral(mockNoise, rv) {
			return false
		}
		remRec = append(remRec, rv)
	}
	if len(remRec) == 0 {
		return true
	}
	// Every remaining recorded value must match a distinct remaining live value
	// through the deterministic callback (bijection on multisets).
	remRecCounts := make(map[string]int, len(remRec))
	for _, rv := range remRec {
		remRecCounts[rv]++
	}
	matchedLive := make(map[string]int, len(recVals))
	for _, rv := range recVals {
		matchedLive[maskURLNoise(rv, noiseRes)]++
	}
	for _, rv := range remRec {
		matchedLive[maskURLNoise(rv, noiseRes)]--
	}
	for _, lv := range liveVals {
		mlv := maskURLNoise(lv, noiseRes)
		if matchedLive[mlv] > 0 {
			matchedLive[mlv]--
			continue
		}
		if lv == "" {
			return false
		}
		red, ok := (*f)(site, lv)
		if !ok || remRecCounts[red] == 0 {
			return false
		}
		remRecCounts[red]--
	}
	for _, left := range remRecCounts {
		if left != 0 {
			return false
		}
	}
	return true
}

// urlNoisePlaceholder is what a url-noise match is replaced with on BOTH the
// recorded and the live side before they are compared, so a covered substring
// stops distinguishing the two.
const urlNoisePlaceholder = "{{keploy.urlnoise}}"

// urlNoisePlaceholderOf is the placeholder for the i-th compiled url-noise
// pattern: distinct per pattern so two whole-path entries (such as
// "^/users/[0-9]+$" and "^/orders/[^/]+$") never collapse their matched paths
// onto the same masked string. Index 0 keeps urlNoisePlaceholder so a
// single-pattern configuration keeps its placeholder bytes unchanged.
// Indices >= 1 are spelled in lowercase ASCII letters only (no digits), so
// queryValueTypeClass classifies every placeholder as "" (never "token") and
// pass 2 never relaxes one pattern's masked value against another pattern's
// or against an unmasked token.
func urlNoisePlaceholderOf(i int) string {
	if i <= 0 {
		return urlNoisePlaceholder
	}
	var buf [16]byte
	pos := len(buf)
	for n := i; n > 0; {
		n--
		pos--
		buf[pos] = byte('a' + n%26)
		n /= 26
	}
	return "{{keploy.urlnoise." + string(buf[pos:]) + "}}"
}

// urlNoiseCache memoizes compiled url-noise patterns. MatchURLPath and
// QueryParamsMatch both run once per CANDIDATE MOCK per proxied request, so
// compiling the configured patterns inline cost O(mocks x patterns)
// regexp.Compile calls on every request — measured at ~12us and ~18KB of
// garbage per QueryParamsMatch call with five patterns configured, against
// ~240ns with none. The patterns come from config (test.globalNoise.url) and
// are fixed for the process lifetime, so compile each one once and share it.
// An invalid pattern is cached as a nil entry: it is logged once and never
// re-attempted.
var urlNoiseCache sync.Map // pattern string -> *regexp.Regexp (nil = invalid)

// compileURLNoise returns the compiled form of the configured url-noise
// patterns, skipping (and logging once) any that do not compile.
func compileURLNoise(logger *zap.Logger, urlNoise []string) []*regexp.Regexp {
	if len(urlNoise) == 0 {
		return nil
	}
	res := make([]*regexp.Regexp, 0, len(urlNoise))
	for _, pat := range urlNoise {
		if cached, ok := urlNoiseCache.Load(pat); ok {
			if re, _ := cached.(*regexp.Regexp); re != nil {
				res = append(res, re)
			}
			continue
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			logger.Debug("skipping invalid url-noise regex", zap.String("pattern", pat), zap.Error(err))
			urlNoiseCache.Store(pat, (*regexp.Regexp)(nil))
			continue
		}
		urlNoiseCache.Store(pat, re)
		res = append(res, re)
	}
	return res
}

// maskURLNoise replaces every url-noise match in s with its pattern's own
// placeholder, so two strings compare equal only where the same patterns
// masked the same places.
func maskURLNoise(s string, noiseRes []*regexp.Regexp) string {
	for i, re := range noiseRes {
		s = re.ReplaceAllLiteralString(s, urlNoisePlaceholderOf(i))
	}
	return s
}

var (
	reSegAllDigits = regexp.MustCompile(`^[0-9]+$`)
	reSegUUID      = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	reSegLongHex   = regexp.MustCompile(`^[0-9a-fA-F]{16,}$`)
)

// looksDynamicSegment reports whether a single URL path segment looks like a
// machine-generated identifier that legitimately varies between record and
// replay. Kept CONSERVATIVE (precision over recall): it covers the unambiguous
// shapes — all-digit ids/timestamps, UUIDs, long hex hashes / Mongo ObjectIds,
// and LONG (>=16) tokens that mix letters and digits (base62/ULID-ish ids and
// composite keys like "amit_1781794443438_47ona3" or "<uuid>.txt"). It does NOT
// match plain alphabetic segments ("users", "profile"), short composite tokens
// ("v1alpha1", "oauth2"), or word-like slugs — all ambiguous with static path
// components and left to explicit url-noise config (test.globalNoise.url).
func looksDynamicSegment(s string) bool {
	return urlSegmentTypeClass(s) != ""
}

// urlSegmentTypeClass classifies a dynamic-looking URL path segment into a stable
// type-class, or "" when the segment is not dynamic-looking. The classes mirror
// looksDynamicSegment's recognized shapes so a LEARNED-dynamic segment can be
// matched on TYPE (its value ignored, its class required to match) instead of the
// value being re-guessed per request. Returning "" for every non-dynamic shape
// keeps looksDynamicSegment byte-for-byte equivalent. See looksDynamicSegment for
// why each shape is (or isn't) treated as dynamic.
func urlSegmentTypeClass(s string) string {
	switch {
	case s == "":
		return ""
	case reSegAllDigits.MatchString(s):
		return "digits"
	case reSegUUID.MatchString(s):
		return "uuid"
	case reSegLongHex.MatchString(s):
		return "hex"
	}
	if len(s) >= 16 {
		hasDigit, hasAlpha := false, false
		for _, r := range s {
			switch {
			case r >= '0' && r <= '9':
				hasDigit = true
			case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
				hasAlpha = true
			}
		}
		if hasDigit && hasAlpha {
			return "token"
		}
	}
	return ""
}

func liveHost(input *req) string {
	if input == nil {
		return ""
	}
	h := ""
	if input.header != nil {
		h = input.header.Get("Host")
	}
	if h == "" && input.url != nil {
		h = input.url.Host
	}
	return strings.ToLower(strings.TrimSpace(h))
}

// relaxed header key matcher (presence-only). absentOK, when non-nil, may
// excuse a recorded header key absent from actual when its recorded value
// matches the open test's incoming value.
func (h *HTTP) HeadersContainKeys(expected map[string]string, actual http.Header, headerNoise map[string][]string, absentOK func(key, recVal string) bool) bool {
	ok, _ := h.headersContainKeysWithAbsentCtx(context.Background(), expected, actual, headerNoise, nil, adaptAbsentOK(absentOK), nil, models.RequestHeaderAbsentNoise{}, "")
	return ok
}

func (h *HTTP) headersContainKeysCtx(ctx context.Context, expected map[string]string, actual http.Header, headerNoise map[string][]string, mockMeta map[string]string, absentOK func(key, recVal string) bool) (bool, []envrewrite.HeaderExcusal) {
	return h.headersContainKeysWithAbsentCtx(ctx, expected, actual, headerNoise, mockMeta, adaptAbsentOK(absentOK), nil, models.RequestHeaderAbsentNoise{}, "")
}

func (h *HTTP) headersContainKeysWithAbsentCtx(ctx context.Context, expected map[string]string, actual http.Header, headerNoise map[string][]string, mockMeta map[string]string, absentVerdict func(key, recVal string) integrations.AbsentHeaderVerdict, absentNames func(key string) bool, absentBucket models.RequestHeaderAbsentNoise, host string) (bool, []envrewrite.HeaderExcusal) {
	shouldIgnore := func(k string) bool {
		lk := strings.ToLower(k)
		// Ignore keploy headers
		if strings.HasPrefix(lk, "keploy") {
			return true
		}
		// Ignore headers that are in noise configuration
		if headerNoise != nil {
			if _, exists := headerNoise[lk]; exists {
				return true
			}
		}
		return false
	}

	// Build a case-insensitive set of actual header keys
	actualKeys := make(map[string]struct{}, len(actual))
	for k := range actual {
		actualKeys[strings.ToLower(k)] = struct{}{}
	}

	var excusals []envrewrite.HeaderExcusal
	// Ensure every non-ignored expected key exists in the request
	for k, recVal := range expected {
		if shouldIgnore(k) {
			if ce := h.Logger.Check(zap.DebugLevel, "header key is ignored"); ce != nil {
				ce.Write(zap.String("header key", k))
			}
			continue
		}
		lk := strings.ToLower(k)
		if _, ok := actualKeys[lk]; !ok {
			verdict := integrations.AbsentVerdictNotGoverned
			if absentVerdict != nil {
				verdict = absentVerdict(lk, recVal)
			}
			if verdict == integrations.AbsentVerdictExcused {
				continue
			}
			if ex, excused := envrewrite.MatchOutgoingHeader(ctx, k, recVal, "", true, false, mockMeta); excused {
				excusals = append(excusals, ex)
				continue
			}
			// Rule 1/2/3 refusals are final: a header marked by Rule 1's stamp
			// or recognised by envrewrite must never be excused by the per-test
			// list or the requestheader bucket.
			if verdict != integrations.AbsentVerdictRefused && !envrewrite.RecognizesOutgoingHeader(ctx, k, recVal, mockMeta) {
				if (absentNames != nil && absentNames(lk)) || absentBucket.Excuses(lk, host) {
					continue
				}
			}
			return false, nil
		}
	}
	return true, excusals
}

// headersContainKeysToleratingAbsentCtx evaluates expected recorded header keys
// against actual for the Pass-1 guarded absent-header-key fallback tier.
// Absent non-ignored keys not already excused by Rule 1, envrewrite, the
// per-test list, or the requestheader bucket are tolerated ONLY when Rule 1 did
// not refuse them, envrewrite does not recognise them, and they are neither
// protected nor presence discriminators (models.IsPass1AbsentHeaderDenied).
func (h *HTTP) headersContainKeysToleratingAbsentCtx(ctx context.Context, expected map[string]string, actual http.Header, headerNoise map[string][]string, mockMeta map[string]string, absentVerdict func(key, recVal string) integrations.AbsentHeaderVerdict, absentNames func(key string) bool, absentBucket models.RequestHeaderAbsentNoise, host string) (bool, []string) {
	actualKeys := make(map[string]struct{}, len(actual))
	for k := range actual {
		actualKeys[strings.ToLower(k)] = struct{}{}
	}
	var tolerated []string
	var seen map[string]struct{}
	for k, recVal := range expected {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "keploy") {
			continue
		}
		if headerNoise != nil {
			if _, exists := headerNoise[lk]; exists {
				continue
			}
		}
		if _, ok := actualKeys[lk]; ok {
			continue
		}
		verdict := integrations.AbsentVerdictNotGoverned
		if absentVerdict != nil {
			verdict = absentVerdict(lk, recVal)
		}
		if verdict == integrations.AbsentVerdictExcused {
			continue
		}
		if _, excused := envrewrite.MatchOutgoingHeader(ctx, k, recVal, "", true, false, mockMeta); excused {
			continue
		}
		if verdict == integrations.AbsentVerdictRefused || envrewrite.RecognizesOutgoingHeader(ctx, k, recVal, mockMeta) {
			return false, nil
		}
		if (absentNames != nil && absentNames(lk)) || absentBucket.Excuses(lk, host) {
			continue
		}
		if models.IsPass1AbsentHeaderDenied(lk) {
			return false, nil
		}
		if seen == nil {
			seen = make(map[string]struct{}, 4)
		}
		if _, dup := seen[lk]; !dup {
			seen[lk] = struct{}{}
			tolerated = append(tolerated, lk)
		}
	}
	if len(tolerated) > 1 {
		slices.Sort(tolerated)
	}
	return true, tolerated
}

func sortMocksByRecordOrder(mocks []*models.Mock) {
	if len(mocks) <= 1 {
		return
	}
	slices.SortStableFunc(mocks, func(a, b *models.Mock) int {
		at, bt := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
		aZero, bZero := at.IsZero(), bt.IsZero()
		if aZero && bZero {
			return 0
		}
		if aZero {
			return 1
		}
		if bZero {
			return -1
		}
		return at.Compare(bt)
	})
}

// schemaMatchTolerateAbsentHeaders executes the Pass-1 guarded absent-header-key
// fallback tier after strict SchemaMatch left zero survivors.
//
// Candidates are restricted strictly to OSS's existing per-test pool
// (own(m) && LifetimePerTest) plus mocks explicitly listed in Mapping.Worker /
// Mapping.Startup (never unnamed lifetime-less session/connection mocks).
// Matching never combines with autoURLDynamic (autoDynamic=false), refuses
// whenever multiple survivors require different absent-key sets, and returns
// survivors in record order (never wall-clock distance).
func (h *HTTP) schemaMatchTolerateAbsentHeaders(ctx context.Context, input *req, candidates []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, headerNoise map[string][]string, urlNoise []string) ([]*models.Mock, []string, error) {
	return h.schemaMatchTolerateAbsentHeadersWithBody(ctx, input, candidates, own, mockDb, headerNoise, nil, urlNoise)
}

func (h *HTTP) schemaMatchTolerateAbsentHeadersWithBody(ctx context.Context, input *req, candidates []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, headerNoise map[string][]string, userBodyNoise map[string][]string, urlNoise []string) ([]*models.Mock, []string, error) {
	if provenswitch.On() || len(candidates) == 0 {
		return nil, nil, nil
	}
	tolerator, ok := mockDb.(integrations.Pass1AbsentTolerator)
	if !ok || !tolerator.TolerateAbsentHeaderKeys() {
		return nil, nil, nil
	}

	reqQuery := input.url.Query()
	inputCTValues := input.header.Values("Content-Type")
	var inputMediaTypes []string
	inputMediaTypesRead := false
	var reqBodyType models.BodyType
	reqBodyTypeRead := false

	absentNames := integrations.AbsentNamesFor(mockDb)
	absentBucket := absentHeaderBucketFrom(ctx)
	host := liveHost(input)
	method := models.Method(input.method)
	exactMode := exactMatchingForCtx(ctx, mockDb)
	var liveDest destination
	var fullStrictNoise strictNoise
	if exactMode {
		liveDest = liveDestination(ctx, input)
		fullStrictNoise = h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(mockDb).withAbsentBucket(absentBucket)
	}

	var perTestSurvivors []*models.Mock
	var workerStartupSurvivors []*models.Mock
	var sharedTolerated []string

	for _, mock := range candidates {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if mock == nil || mock.Spec.HTTPReq == nil {
			continue
		}
		if exactMode && hasVariables(mock) {
			continue
		}
		isPerTest := own != nil && own(mock) && mock.TestModeInfo.Lifetime == models.LifetimePerTest
		isWorkerStartup := !isPerTest && tolerator.IsExplicitWorkerOrStartup(mock.Name)
		if !isPerTest && !isWorkerStartup {
			continue
		}
		if mock.Spec.HTTPReq.Method != method {
			continue
		}
		if !h.matchURLPathWithRawNoise(ctx, mock.Spec.HTTPReq.URL, input.url.Path, input.url.EscapedPath(), urlNoise, mock.Noise, false) {
			continue
		}
		mockCT := mock.Spec.HTTPReq.Header["Content-Type"]
		if len(inputCTValues) > 0 && mockCT != "" {
			mockMediaTypes := parseMediaTypes(mockCT)
			if !inputMediaTypesRead {
				inputMediaTypes = parseMediaTypes(strings.Join(inputCTValues, ","))
				inputMediaTypesRead = true
			}
			if mediaTypesRefused(mockMediaTypes, inputMediaTypes) {
				continue
			}
		}
		if !expectContinueRefusedOnly(ctx) && !h.matchMockBodyType(mock, input.body, &reqBodyType, &reqBodyTypeRead) {
			continue
		}
		absentVerdict := integrations.AbsentVerdictFor(mockDb, mock)
		hdrOK, tolerated := h.headersContainKeysToleratingAbsentCtx(ctx, mock.Spec.HTTPReq.Header, input.header, headerNoise, mock.Spec.Metadata, absentVerdict, absentNames, absentBucket, host)
		if !hdrOK || len(tolerated) == 0 {
			continue
		}
		if exactMode {
			// Under ExactMatching(), validate the ENTIRE request via strictDiff
			// (destination, path, query, headers, body, Spec.Clocks,
			// declaredClockFields/noiseBarred, JWT claims, envrewrite, and
			// exact 64-bit JSON numbers) and allow fallback ONLY when every
			// strict diff is a tolerated absent recorded header.
			tolSet := make(map[string]bool, len(tolerated))
			for _, tk := range tolerated {
				tolSet[strings.ToLower(tk)] = true
			}
			diffs := strictDiff(ctx, input, liveDest, mock, fullStrictNoise)
			onlyToleratedAbsent := true
			for _, f := range diffs {
				if f.diff.Kind != models.DiffKindMissingInLive || f.pattern != nil || f.clock || f.why != "" {
					onlyToleratedAbsent = false
					break
				}
				name, isHdr := strings.CutPrefix(f.diff.Path, "header.")
				if !isHdr || !tolSet[strings.ToLower(name)] {
					onlyToleratedAbsent = false
					break
				}
			}
			if !onlyToleratedAbsent {
				continue
			}
		}
		if !h.queryParamsMatchWithNoise(ctx, mock.Spec.HTTPReq.URLParams, reqQuery, urlNoise, mock.Noise, mock.Spec.ReqBodyNoise, false) {
			matchedViaURLQuery := false
			if ((len(mock.Spec.HTTPReq.URLParams) == 0 && strings.IndexByte(mock.Spec.HTTPReq.URL, '?') >= 0) || len(mock.Noise) > 0) && hasURLRedaction() && len(reqQuery) > 0 {
				if recU, pErr := parseRecordedURL(mock.Spec.HTTPReq.URL); pErr == nil && recU.RawQuery != "" {
					if recURLQuery := recU.Query(); len(recURLQuery) > 0 {
						joined := make(map[string]string, len(recURLQuery))
						for k, vs := range recURLQuery {
							joined[k] = strings.Join(vs, ", ")
						}
						matchedViaURLQuery = h.queryParamsMatchWithNoise(ctx, joined, reqQuery, urlNoise, mock.Noise, mock.Spec.ReqBodyNoise, false)
					}
				}
			}
			if !matchedViaURLQuery {
				continue
			}
		}
		if sharedTolerated == nil {
			sharedTolerated = tolerated
		} else if !slices.Equal(sharedTolerated, tolerated) {
			return nil, nil, nil
		}
		if isPerTest {
			perTestSurvivors = append(perTestSurvivors, mock)
		} else {
			workerStartupSurvivors = append(workerStartupSurvivors, mock)
		}
	}

	if len(perTestSurvivors) == 0 && len(workerStartupSurvivors) == 0 {
		return nil, nil, nil
	}
	sortMocksByRecordOrder(perTestSurvivors)
	sortMocksByRecordOrder(workerStartupSurvivors)
	out := make([]*models.Mock, 0, len(perTestSurvivors)+len(workerStartupSurvivors))
	out = append(out, perTestSurvivors...)
	out = append(out, workerStartupSurvivors...)
	if hasURLRedaction() && len(out) > 1 {
		sortByRedactedURLSlots(input, out, compileURLNoise(h.Logger, urlNoise))
	}
	return out, sharedTolerated, nil
}

func recordPass1ToleratedAbsentHeaders(ctx context.Context, how *servedAs, mockDb integrations.MockMemDb, mock *models.Mock, input *req, toleratedKeys []string) {
	if len(toleratedKeys) == 0 || mock == nil {
		return
	}
	host := liveHost(input)
	entries := make([]models.ExcusedAbsentHeader, len(toleratedKeys))
	for i, k := range toleratedKeys {
		entries[i] = models.ExcusedAbsentHeader{
			Name:   k,
			Source: models.ExcusedAbsentHeaderSourcePass1Tolerated,
			Host:   host,
		}
	}
	integrations.RecordExcusedAbsentHeaderNames(mockDb, mock, entries)
	if how != nil {
		how.toleratedAbsentKeys = toleratedKeys
	} else {
		reportHeaderAbsentTolerated(ctx, input, mock, toleratedKeys, integrations.CallRound{})
	}
}

// hasExcusedAbsentHeaderNamesForHTTP reports whether serving mock for input
// relies on any per-test ExcusedAbsentHeaderNames entry or requestheader bucket
// entry (so callers skip req_body_noise detection on that serve).
func hasExcusedAbsentHeaderNamesForHTTP(ctx context.Context, mockDb integrations.MockMemDb, mock *models.Mock, input *req, headerNoise map[string][]string) bool {
	if mock == nil || input == nil || mock.Spec.HTTPReq == nil || len(mock.Spec.HTTPReq.Header) == 0 {
		return false
	}
	absentNames := integrations.AbsentNamesFor(mockDb)
	absentBucket := absentHeaderBucketFrom(ctx)
	if absentNames == nil && absentBucket.Empty() {
		return false
	}
	absentVerdict := integrations.AbsentVerdictFor(mockDb, mock)
	return len(excusedAbsentHeaderNamesForHTTP(ctx, mock, input.header, liveHost(input), headerNoise, absentVerdict, absentNames, absentBucket)) > 0
}

// recordServedAbsentExcusedForHTTP records both Rule 1 absent agent-header
// excusals and per-test-list / requestheader-bucket excusals for the single
// winning mock that was claimed and served.
func recordServedAbsentExcusedForHTTP(ctx context.Context, mockDb integrations.MockMemDb, mock *models.Mock, input *req, headerNoise map[string][]string, strict bool) {
	if mock == nil || input == nil || mock.Spec.HTTPReq == nil || len(mock.Spec.HTTPReq.Header) == 0 {
		return
	}
	if ap, ok := mockDb.(integrations.AbsentPropagatedMatcher); ok {
		if absentOK := ap.AbsentOK(mock); absentOK != nil {
			if keys := excusedAbsentHeadersForHTTP(mock, input.header, headerNoise, absentOK, strict); len(keys) > 0 {
				ap.RecordServedAbsentExcused(mock, keys)
			}
		}
	}
	if am, ok := mockDb.(integrations.AbsentNamesMatcher); ok {
		absentBucket := absentHeaderBucketFrom(ctx)
		var absentNames func(string) bool
		if am.HasAbsentNames() {
			absentNames = am.AbsentNameOK
		}
		if absentNames != nil || !absentBucket.Empty() {
			absentVerdict := integrations.AbsentVerdictFor(mockDb, mock)
			if exc := excusedAbsentHeaderNamesForHTTP(ctx, mock, input.header, liveHost(input), headerNoise, absentVerdict, absentNames, absentBucket); len(exc) > 0 {
				am.RecordExcusedAbsentHeaderNames(mock, exc)
			}
		}
	}
}

func excusedAbsentHeaderNamesForHTTP(ctx context.Context, mock *models.Mock, live http.Header, host string, headerNoise map[string][]string, absentVerdict func(key, recVal string) integrations.AbsentHeaderVerdict, absentNames func(key string) bool, absentBucket models.RequestHeaderAbsentNoise) []models.ExcusedAbsentHeader {
	if (absentNames == nil && absentBucket.Empty()) || mock == nil || mock.Spec.HTTPReq == nil || len(mock.Spec.HTTPReq.Header) == 0 {
		return nil
	}
	liveKeys := make(map[string]struct{}, len(live))
	for k := range live {
		liveKeys[strings.ToLower(k)] = struct{}{}
	}
	var out []models.ExcusedAbsentHeader
	seen := make(map[string]struct{})
	for _, k := range sortedStringKeys(mock.Spec.HTTPReq.Header) {
		lk := strings.ToLower(k)
		if _, dup := seen[lk]; dup {
			continue
		}
		seen[lk] = struct{}{}
		if strings.HasPrefix(lk, "keploy") {
			continue
		}
		if headerNoise != nil {
			if _, exists := headerNoise[lk]; exists {
				continue
			}
		}
		if _, inLive := liveKeys[lk]; inLive {
			continue
		}
		rv := mock.Spec.HTTPReq.Header[k]
		verdict := integrations.AbsentVerdictNotGoverned
		if absentVerdict != nil {
			verdict = absentVerdict(lk, rv)
		}
		if verdict == integrations.AbsentVerdictExcused || verdict == integrations.AbsentVerdictRefused {
			continue
		}
		if _, excused := envrewrite.MatchOutgoingHeader(ctx, k, rv, "", true, false, mock.Spec.Metadata); excused {
			continue
		}
		if envrewrite.RecognizesOutgoingHeader(ctx, k, rv, mock.Spec.Metadata) {
			continue
		}
		if absentNames != nil && absentNames(lk) {
			out = append(out, models.ExcusedAbsentHeader{
				Name:   lk,
				Source: models.ExcusedAbsentHeaderSourceList,
				Host:   host,
			})
			continue
		}
		if absentBucket.Excuses(lk, host) {
			out = append(out, models.ExcusedAbsentHeader{
				Name:   lk,
				Source: models.ExcusedAbsentHeaderSourceBucket,
				Host:   host,
			})
		}
	}
	return out
}

func excusedAbsentHeadersForHTTP(mock *models.Mock, live http.Header, headerNoise map[string][]string, absentOK func(key, recVal string) bool, strict bool) []string {
	if absentOK == nil || mock == nil || mock.Spec.HTTPReq == nil || len(mock.Spec.HTTPReq.Header) == 0 {
		return nil
	}
	liveKeys := make(map[string]struct{}, len(live))
	for k := range live {
		liveKeys[strings.ToLower(k)] = struct{}{}
	}
	var strictWhole map[string]bool
	if strict && len(headerNoise) > 0 {
		strictWhole = make(map[string]bool, len(headerNoise))
		for k, v := range headerNoise {
			if len(v) == 0 {
				strictWhole[strings.ToLower(k)] = true
			}
		}
	}
	var excused []string
	seen := make(map[string]struct{})
	for _, k := range sortedStringKeys(mock.Spec.HTTPReq.Header) {
		lk := strings.ToLower(k)
		if _, dup := seen[lk]; dup {
			continue
		}
		seen[lk] = struct{}{}
		if strings.HasPrefix(lk, "keploy") {
			continue
		}
		if strict {
			if lk == "host" || lk == "content-length" || strictWhole[lk] {
				continue
			}
		} else if headerNoise != nil {
			if _, exists := headerNoise[lk]; exists {
				continue
			}
		}
		if _, inLive := liveKeys[lk]; inLive {
			continue
		}
		if absentOK(lk, mock.Spec.HTTPReq.Header[k]) {
			excused = append(excused, lk)
		}
	}
	return excused
}

// queryValueTypeClass classifies a query-param VALUE into the dynamic
// type-class it belongs to ("digits" / "uuid" / "hex" / "token"), or "" when it
// is not machine-generated enough to treat as dynamic. It mirrors the path
// classifier urlSegmentTypeClass but is deliberately STRICTER about bare
// integers: in a path, position gives a number its meaning (/users/55 is
// unmistakably an id), whereas a bare small integer in a query is overwhelmingly
// a page / limit / offset / count, and collapsing ?page=2 onto ?page=3 would
// re-open the very "wrong recorded response" bug this gate exists to close. So a
// digit run counts as dynamic ("digits") only when it is LONG (epoch
// seconds/millis, snowflake ids and the like); a short one is static ("").
//
// The class is what makes the auto-dynamic query relaxation TYPE-AWARE: a
// differing value is tolerated only when both sides share the same class, so a
// rotating ?id=<uuid> no longer collapses onto a numeric ?id=<10-digit> (a
// different value space, hence a different resource).
const minDynamicQueryDigits = 10

func queryValueTypeClass(s string) string {
	if reSegAllDigits.MatchString(s) {
		if len(s) >= minDynamicQueryDigits {
			return "digits"
		}
		return "" // short bare integer: page / limit / offset — never dynamic
	}
	return urlSegmentTypeClass(s)
}

// looksDynamicQueryValue reports whether a query-param VALUE looks like a
// machine-generated token that legitimately varies between record and replay.
// It is the boolean view of queryValueTypeClass and stays byte-for-byte
// equivalent to "class != \"\"".
func looksDynamicQueryValue(s string) bool {
	return queryValueTypeClass(s) != ""
}

// maskAndSort applies url noise to every member and sorts the result, so two
// value sets can be compared order-independently.
func maskAndSort(vals []string, noiseRes []*regexp.Regexp) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = maskURLNoise(v, noiseRes)
	}
	sort.Strings(out)
	return out
}

// QueryParamsMatch reports whether the recorded query params (mockParams) and the
// live request's query (reqQuery) match on BOTH key set AND value.
//
// MapsHaveSameKeys — the previous gate here — compared only key presence/counts,
// never VALUES: a mock recorded for /search?id=A would satisfy a live request for
// /search?id=B, so a distinct query could be served the wrong recorded response.
// QueryParamsMatch keeps the exact same bidirectional key-set contract (ignoring
// keploy-prefixed keys) and additionally compares each shared key's value.
//
// Values are compared in the recorded form: pkg.URLParams stores a recorded param
// as ", "-joined (map[string]string), so the live side is joined the same way
// (strings.Join(reqQuery[key], ", ")). Note this join is lossy — ?q=a,%20b (one
// value) and ?q=a&q=b (two values) both record as "a, b" and therefore compare
// equal. That ambiguity predates this gate (it is inherent to pkg.URLParams) and
// only bounds how strict the value check can be; it never makes a genuinely
// different value match.
//
// urlNoise is applied to BOTH sides before comparison using the same
// compile-and-replace-with-placeholder approach MatchURLPath uses, so a param
// value covered by url noise still matches while a genuinely different value does
// not. The patterns are compiled lazily and memoized (see compileURLNoise): the
// exact fast path settles every param of a request that did not drift, so a
// configured noise list costs nothing until a value actually differs.
//
// A REPEATED param (same key more than once) is compared ORDER-INDEPENDENTLY:
// the recorded ", "-joined value is split back into its members, each side is
// url-noise-masked per member and sorted before comparison. This
// mirrors pkg.CompareMultiValueHeaders so repeated query params and repeated
// headers agree — a reorder of the same values (e.g. ?tag=a&tag=b vs
// ?tag=b&tag=a, which are the same request per HTTP) still matches, while a
// genuinely different value does not. Single-value params (the common case) take
// the exact fast path and are unaffected.
//
// autoDynamic mirrors MatchURLPath's auto-detected dynamic path segments and is
// the zero-config DEFAULT for values, set only on SchemaMatch's SECOND pass —
// after an exact + url-noise pass over every mock found nothing, i.e. when the
// alternative is a "no matching mock" 502. Without it a rotating value that
// needs no config in the path (/items/<uuid>) would hard-fail in the query
// (?id=<uuid>), which is the same non-deterministic-id 502 that pass 2 exists to
// prevent. A differing member is tolerated only when it looks machine-generated
// AND shares the same dynamic type-class on BOTH sides (see
// queryValueTypeClass), so deterministic queries, genuinely-distinct values, and
// cross-type drift (a uuid vs a number) are never relaxed. Disable via
// OutgoingOptions.DisableAutoURLDynamic.
func (h *HTTP) QueryParamsMatch(mockParams map[string]string, reqQuery url.Values, urlNoise []string, autoDynamic bool) bool {
	return h.queryParamsMatchCtx(context.Background(), mockParams, reqQuery, urlNoise, autoDynamic)
}

func (h *HTTP) queryParamsMatchCtx(ctx context.Context, mockParams map[string]string, reqQuery url.Values, urlNoise []string, autoDynamic bool) bool {
	return h.queryParamsMatchWithNoise(ctx, mockParams, reqQuery, urlNoise, nil, nil, autoDynamic)
}

func (h *HTTP) queryParamsMatchWithNoise(ctx context.Context, mockParams map[string]string, reqQuery url.Values, urlNoise, mockNoise []string, mockReqNoise map[string][]string, autoDynamic bool) bool {
	return h.queryParamsMatchWithNoiseOpts(ctx, mockParams, reqQuery, urlNoise, mockNoise, mockReqNoise, autoDynamic, false, dynamicval.Options{}, nil)
}

func (h *HTTP) queryParamsMatchWithNoiseOpts(ctx context.Context, mockParams map[string]string, reqQuery url.Values, urlNoise, mockNoise []string, mockReqNoise map[string][]string, autoDynamic, allowOutsideDatedQuery bool, dynOpts dynamicval.Options, allowSoleAPIKey func() bool) bool {
	shouldIgnore := func(key string) bool {
		return strings.HasPrefix(strings.ToLower(key), "keploy")
	}

	// Enforce the same bidirectional key-set contract as MapsHaveSameKeys,
	// excusing a recorded query parameter omitted on replay only when its
	// recorded value matches an admission-emptied env var.
	for key, recorded := range mockParams {
		if shouldIgnore(key) {
			continue
		}
		if _, exists := reqQuery[key]; !exists {
			if _, emptied := envrewrite.MatchEmptied(ctx, recorded); emptied {
				continue
			}
			return false
		}
	}
	for key := range reqQuery {
		if shouldIgnore(key) {
			continue
		}
		if _, exists := mockParams[key]; !exists {
			return false
		}
	}

	// A SigV4 presigned URL whose recording redacted its credential still
	// keeps its scope: another region, service or terminator is another call.
	if len(mockNoise) > 0 && hasURLRedaction() && mockParamRedacted(mockParams, amzCredential, mockNoise) {
		rec := make(url.Values, len(mockParams))
		for k, v := range mockParams {
			rec[k] = strings.Split(v, ", ")
		}
		if _, diffs := presignedDiffs(rec, reqQuery); len(diffs) > 0 {
			return false
		}
	}

	// Value compare for each shared, non-keploy key.
	var (
		noiseRes      []*regexp.Regexp
		noiseCompiled bool
	)
	for key, recorded := range mockParams {
		if shouldIgnore(key) {
			continue
		}
		liveVals, exists := reqQuery[key]
		if !exists {
			continue // already verified as admission-emptied above
		}
		actual := strings.Join(liveVals, ", ")
		if recorded == actual {
			continue // exact match — covers every single-value param
		}
		if _, matched := envrewrite.MatchValue(ctx, recorded, actual); matched {
			continue
		}
		if len(liveVals) == 1 && mockQueryParamMarkedNoise(mockReqNoise, key) {
			continue
		}
		// Something drifted on this key: compile the noise patterns now (once
		// per call, memoized process-wide) rather than on every candidate mock.
		if !noiseCompiled {
			noiseRes, noiseCompiled = compileURLNoise(h.Logger, urlNoise), true
		}
		if len(liveVals) == 1 && len(noiseRes) > 0 && maskURLNoise(recorded, noiseRes) == maskURLNoise(actual, noiseRes) {
			continue
		}
		// Values differ as-joined. If the recorded value is a single redacted
		// stand-in for the whole joined parameter text, verify it directly.
		if len(mockNoise) > 0 && hasURLRedaction() && redactedURLValueMatches(mockNoise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: key}, recorded, actual) {
			continue
		}
		// Compare order-independently: split the recorded value back into
		// members, mask each side with url noise, and sort before comparing
		// (mirrors CompareMultiValueHeaders). A reorder of the same values
		// matches; a real difference still fails.
		recVals := strings.Split(recorded, ", ")
		if len(recVals) != len(liveVals) {
			return false
		}
		if len(mockNoise) > 0 && hasURLRedaction() {
			if queryValuesMatchModuloRedacted(key, recVals, liveVals, noiseRes, mockNoise) {
				continue
			}
		}
		rv, av := maskAndSort(recVals, noiseRes), maskAndSort(liveVals, noiseRes)
		for i := range rv {
			if rv[i] == av[i] {
				continue
			}
			if _, matched := envrewrite.MatchValue(ctx, rv[i], av[i]); matched {
				continue
			}
			// Fallback only (pass 2): tolerate a member that looks
			// machine-generated on BOTH sides AND shares the SAME dynamic
			// type-class — so a rotating ?id=<uuid> matches another uuid but NOT a
			// numeric ?id=<10-digit>: a value that changed TYPE is a different
			// resource, not the same id drifting (mirrors MatchURLPath's
			// type-aware path relax). Was "both look dynamic (any shape)", which
			// let a uuid collapse onto a long int / hash and serve the wrong
			// recorded response. Sorting can misalign two multi-value sets that
			// each carry a dynamic member, so this is a best-effort relaxation for
			// repeated params; the single-value case (len 1, the one that matters)
			// is exact.
			//
			// Same proxy-not-guarantee trade-off as the path classifier: a
			// ~16-char hex id coincidentally all-decimal on one side can class
			// differently and false-reject (~1/900, negligible for longer ids) —
			// the loud, safe direction versus the silent wrong-mock this replaces.
			if autoDynamic && !dynOpts.RecordedAt.IsZero() && !dynOpts.Now.IsZero() {
				if moved, _ := isMovedClockTimePairExact("query."+key, rv[i], av[i], dynOpts); moved {
					continue
				}
				if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(rv[i], av[i], dynOpts); isDated {
					if dv == dynamicval.VerdictDifferent {
						return false
					}
					continue
				}
				if allowOutsideDatedQuery {
					if v, isCal := matchHTTPDatedPathSegment(rv[i], av[i], dynOpts); isCal && v != dynamicval.VerdictDifferent {
						continue
					}
					if isClockDateOrTimePair(rv[i], dynOpts.RecordedAt, av[i], dynOpts.Now) {
						continue
					}
					if !isClockDateOrTimePair(rv[i], dynOpts.RecordedAt, av[i], dynOpts.Now) &&
						isOutsidePlainNumberedID(rv[i]) && isOutsidePlainNumberedID(av[i]) {
						return false
					}
				}
			}
			if c := queryValueTypeClass(rv[i]); autoDynamic && c != "" && c == queryValueTypeClass(av[i]) {
				// The param's name and the class only: its values are
				// the application's content (a rotating token, most often).
				if ce := h.Logger.Check(zap.DebugLevel, "http query: value treated as auto-detected dynamic"); ce != nil {
					ce.Write(zap.String("param", models.KeyShape(key)), zap.String("type class", c))
				}
				continue
			}
			if strong, _ := isAPIKeyQueryParamName("query." + key); autoDynamic && (strong || strings.EqualFold(key, "key")) {
				if isKnownAPIKeyQueryParamValues("query."+key, rv[i], av[i]) && (allowSoleAPIKey == nil || allowSoleAPIKey()) {
					continue
				}
			}
			return false
		}
	}

	return true
}

func (h *HTTP) SchemaMatch(ctx context.Context, input *req, unfilteredMocks []*models.Mock, headerNoise map[string][]string, urlNoise []string, autoDynamic bool) ([]*models.Mock, error) {
	var (
		schemaMatched  []*models.Mock
		redactedSlots  []int
		unmatchedSlots []int
		hasRedacted    bool
		hasUnmatched   bool
		urlNoiseRes    []*regexp.Regexp
		urlNoiseBuilt  bool
	)

	// Parse the live query once, not once per candidate mock: url.Query()
	// re-parses and re-allocates the whole query string on every call and this
	// loop runs over the full mock set on every proxied request.
	reqQuery := input.url.Query()

	db := storeOf(ctx)

	// Under the proven switch a recorded request answers only a request to
	// the same place (strict.go): the same authority.
	proven := exactMatchingForCtx(ctx, db)
	var live destination
	if proven {
		live = liveDestination(ctx, input)
	}

	// The request's side of the content-type check, read once for the pool.
	inputCTValues := input.header.Values("Content-Type")
	var inputMediaTypes []string
	inputMediaTypesRead := false
	var reqBodyType models.BodyType
	reqBodyTypeRead := false

	absentNames := integrations.AbsentNamesFor(db)
	absentBucket := absentHeaderBucketFrom(ctx)
	host := liveHost(input)

	// Method and path are checked first. Each check below is a filter of its
	// own, so their order changes no result, only which check a debug line
	// names for a mock that fails several. These two cost a string compare
	// and a read of the parsed path (recordedURLPath) and reject nearly every
	// mock of a large pool, so the costlier checks run only on the mocks of
	// this call's method and path. Under url noise or auto-dynamic matching
	// the path check is MatchURLPath's full compare, mock by mock, as before.
	method := models.Method(input.method)
	allowOutsideDatedQuery := false
	if out, pinned := outsideTestPinned(ctx); pinned && out && (input.method == "GET" || input.method == "HEAD") {
		allowOutsideDatedQuery = true
	}
	// Lazily evaluate whether the route carries at most one recorded API key
	// so queryParamsMatchWithNoiseOpts only relaxes credential-shaped API-key
	// parameters when a single key was recorded at this route (O(N) once).
	soleAPIKeyComputed := false
	soleAPIKeyOK := false
	allowSoleAPIKey := func() bool {
		if !soleAPIKeyComputed {
			soleAPIKeyOK = soleAPIKeyRecordedAtRoute(db, unfilteredMocks, input)
			soleAPIKeyComputed = true
		}
		return soleAPIKeyOK
	}

	for _, mock := range unfilteredMocks {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// HTTP method match
		if mock.Spec.HTTPReq.Method != method {
			if ce := h.Logger.Check(zap.DebugLevel, "The method of mock and request aren't the same"); ce != nil {
				ce.Write(zap.String("mock name", mock.Name))
			}
			continue
		}

		// URL path match
		var pathDynOpts dynamicval.Options
		if autoDynamic {
			pathDynOpts = dynamicval.Options{
				RecordedAt: recordedTimestampOf(mock),
				Now:        integrations.AppClockNow(db, time.Now()),
			}
		}
		if !h.matchURLPathWithRawNoiseOpts(ctx, mock.Spec.HTTPReq.URL, input.url.Path, input.url.EscapedPath(), urlNoise, mock.Noise, autoDynamic, pathDynOpts) {
			if ce := h.Logger.Check(zap.DebugLevel, "The url path of mock and request aren't the same"); ce != nil {
				// Both paths in their shape: a segment of either can hold
				// a token, whatever a recording redacted.
				mockPath, _ := recordedURLPath(mock.Spec.HTTPReq.URL)
				recorded := &url.URL{Path: mockPath}
				// The call by its path tag, which the console and the report
				// print beside it where it misses; the recording's path by
				// its shape alone: no console or report line prints a
				// recording's path beside a tag.
				ce.Write(zap.String("mock name", mock.Name), zap.String("input path", utils.URLPathShape(input.url)), utils.PathTagField(models.URLPathTag(ctx, input.method, input.url)),
					zap.String("mock path", utils.URLPathShape(recorded)),
					zap.Int("differs at segment", pathDiffersAt(recorded.EscapedPath(), input.url.EscapedPath())))
			}
			continue
		}

		// Content type check — only enforced when both the request and
		// the mock specify a Content-Type. Compares only the media type
		// (ignoring parameters like charset) so that trivial differences
		// such as "application/json" vs "application/json;charset=UTF-8"
		// don't prevent a match. If either side omits Content-Type,
		// matching falls through to the other criteria.
		mockCT := mock.Spec.HTTPReq.Header["Content-Type"]
		if len(inputCTValues) > 0 && mockCT != "" {
			mockMediaTypes := parseMediaTypes(mockCT)
			if !inputMediaTypesRead {
				inputMediaTypes = parseMediaTypes(strings.Join(inputCTValues, ","))
				inputMediaTypesRead = true
			}
			if mediaTypesRefused(mockMediaTypes, inputMediaTypes) {
				if ce := h.Logger.Check(zap.DebugLevel, "The content type of mock and request aren't the same"); ce != nil {
					ce.Write(zap.String("mock name", mock.Name),
						zap.Strings("input media types", inputMediaTypes),
						zap.Strings("mock media types", mockMediaTypes))
				}
				continue
			}
		}
		// Body type check (skipped during headers-only pre-100-continue checks
		// where input.body has not been read yet).
		if !expectContinueRefusedOnly(ctx) && !h.matchMockBodyType(mock, input.body, &reqBodyType, &reqBodyTypeRead) {
			if ce := h.Logger.Check(zap.DebugLevel, "The body of mock and request aren't of same type"); ce != nil {
				ce.Write(zap.String("mock name", mock.Name))
			}
			continue
		}

		if proven && !sameDestination(live, recordedDestination(mock)) {
			if ce := h.Logger.Check(zap.DebugLevel, "the mock was recorded for another destination"); ce != nil {
				ce.Write(zap.String("mock name", mock.Name))
			}
			continue
		}

		// Header key match (presence-only; extra request headers allowed)
		absentVerdict := integrations.AbsentVerdictFor(db, mock)
		if ok, _ := h.headersContainKeysWithAbsentCtx(ctx, mock.Spec.HTTPReq.Header, input.header, headerNoise, mock.Spec.Metadata, absentVerdict, absentNames, absentBucket, host); !ok {
			if ce := h.Logger.Check(zap.DebugLevel, "headers missing required keys for mock name"); ce != nil {
				ce.Write(zap.String("mock name", mock.Name),
					zap.Strings("expected header keys", headerNames(mock.Spec.HTTPReq.Header)),
					zap.Strings("input header keys", headerNames(input.header)))
			}
			continue
		}

		// Query parameter match (key set AND value; url noise aware).
		// When URLParams recorded a repeated key as a single redacted joined
		// string while URL holds the individual redacted values, fall back to
		// the parsed URL query parameters.
		if !h.queryParamsMatchWithNoiseOpts(ctx, mock.Spec.HTTPReq.URLParams, reqQuery, urlNoise, mock.Noise, mock.Spec.ReqBodyNoise, autoDynamic, allowOutsideDatedQuery, pathDynOpts, allowSoleAPIKey) {
			matchedViaURLQuery := false
			if ((len(mock.Spec.HTTPReq.URLParams) == 0 && strings.IndexByte(mock.Spec.HTTPReq.URL, '?') >= 0) || len(mock.Noise) > 0) && hasURLRedaction() && len(reqQuery) > 0 {
				if recU, pErr := parseRecordedURL(mock.Spec.HTTPReq.URL); pErr == nil && recU.RawQuery != "" {
					if recURLQuery := recU.Query(); len(recURLQuery) > 0 {
						joined := make(map[string]string, len(recURLQuery))
						for k, vs := range recURLQuery {
							joined[k] = strings.Join(vs, ", ")
						}
						matchedViaURLQuery = h.queryParamsMatchWithNoiseOpts(ctx, joined, reqQuery, urlNoise, mock.Noise, mock.Spec.ReqBodyNoise, autoDynamic, allowOutsideDatedQuery, pathDynOpts, allowSoleAPIKey)
					}
				}
			}
			if !matchedViaURLQuery {
				if ce := h.Logger.Check(zap.DebugLevel, "The query params of mock and request aren't the same"); ce != nil {
					ce.Write(zap.String("mock name", mock.Name))
				}
				continue
			}
		}

		// Track masked URL slot counts so verified masked matches always
		// outrank unmatched masked candidates (and exact-literal matches with
		// 0 masked slots still outrank 1-slot verified masked matches).
		schemaMatched = append(schemaMatched, mock)
		if hasURLRedaction() {
			slots, unmatched := 0, 0
			if len(mock.Noise) > 0 {
				if !urlNoiseBuilt {
					urlNoiseRes, urlNoiseBuilt = compileURLNoise(h.Logger, urlNoise), true
				}
				slots, unmatched = httpURLRedactedSlotCounts(input, mock, urlNoiseRes)
				if slots > 0 {
					hasRedacted = true
				}
				if unmatched > 0 {
					hasUnmatched = true
				}
			}
			redactedSlots = append(redactedSlots, slots)
			unmatchedSlots = append(unmatchedSlots, unmatched)
		}
	}

	// When a registered URL redaction verifier is active and a candidate's
	// secret-redacted URL slot failed deterministic verification, drop it
	// regardless of KEPLOY_PROVEN so an unrecorded live key never receives
	// another caller's recorded answer.
	if hasUnmatched {
		kept := schemaMatched[:0]
		keptSlots := redactedSlots[:0]
		keptUnmatched := unmatchedSlots[:0]
		for i, m := range schemaMatched {
			if unmatchedSlots[i] == 0 {
				kept = append(kept, m)
				keptSlots = append(keptSlots, redactedSlots[i])
				keptUnmatched = append(keptUnmatched, 0)
			}
		}
		schemaMatched = kept
		redactedSlots = keptSlots
		unmatchedSlots = keptUnmatched
		hasUnmatched = false
	}

	if (hasRedacted || hasUnmatched) && len(schemaMatched) > 1 {
		type ranked struct {
			m         *models.Mock
			slots     int
			unmatched int
		}
		items := make([]ranked, len(schemaMatched))
		for i, m := range schemaMatched {
			items[i] = ranked{m: m, slots: redactedSlots[i], unmatched: unmatchedSlots[i]}
		}
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].unmatched != items[j].unmatched {
				return items[i].unmatched < items[j].unmatched
			}
			return items[i].slots < items[j].slots
		})
		for i, it := range items {
			schemaMatched[i] = it.m
		}
	}

	return schemaMatched, nil
}

// byteEqualBody is the first of mocks whose recorded body is body, byte for
// byte: the exact-body pass's first answer (exactBodyMatch, keyedExactBody).
func (h *HTTP) byteEqualBody(body []byte, mocks []*models.Mock) *models.Mock {
	for _, mock := range mocks {
		if mock.Spec.HTTPReq.EffectiveBody() == string(body) {
			if ce := h.Logger.Check(zap.DebugLevel, "http mock matched"); ce != nil {
				ce.Write(zap.String("mock", mock.Name),
					zap.Float64("match_percentage", 100.0),
					zap.String("match_type", "exact_body"))
			}
			return mock
		}
	}
	return nil
}

// ExactBodyMatch performs exact body matching with noise awareness.
// First pass: fast string equality.
// Second pass: noise-aware comparison that skips obfuscated fields identified
// by Mock.Noise patterns. Three body shapes are handled in the second pass:
//  1. A mock body that is itself entirely a noise value — auto-match.
//  2. application/x-www-form-urlencoded — per-segment noise check (see
//     formBodiesMatchModuloNoise). Lets a noise regex of the shape
//     ^<key>=[^&]+$ wildcard a rotating field (IRSA WebIdentityToken=…,
//     OAuth client_assertion=…, etc.) without depending on the SDK to
//     produce byte-identical request bodies at replay.
//  3. JSON — field-by-field comparison via JSONBodyMatchScore.
func (h *HTTP) ExactBodyMatch(body []byte, schemaMatched []*models.Mock) (bool, *models.Mock) {
	return h.exactBodyMatch(body, schemaMatched, func(*models.Mock) bool { return true })
}

// exactBodyMatch is ExactBodyMatch whose second pass, which excuses the
// values the obfuscator redacted, matches a mock only when held allows it:
// the replay holds keploy.yml's request-body patterns there (PatternDrift).
func (h *HTTP) exactBodyMatch(body []byte, schemaMatched []*models.Mock, held func(*models.Mock) bool) (bool, *models.Mock) {
	return h.exactBodyMatchCtx(context.Background(), body, schemaMatched, held)
}

func (h *HTTP) exactBodyMatchCtx(ctx context.Context, body []byte, schemaMatched []*models.Mock, held func(*models.Mock) bool) (bool, *models.Mock) {
	// Log all mock names in a single line for better readability
	if ce := h.Logger.Check(zap.DebugLevel, "mocks under consideration for exact body match"); ce != nil {
		ce.Write(zap.Strings("mock names", mockNamesOf(schemaMatched)), zap.Int("req body bytes", len(body)))
	}

	// First pass: exact string match (fastest path)
	if mock := h.byteEqualBody(body, schemaMatched); mock != nil {
		return true, mock
	}

	// Auto-replay admission-rewritten env pass: match a unique body whose only
	// differences are exact admission env rewrites, before mocknoise learns.
	if envrewrite.Active(ctx) {
		reqBodyStr := string(body)
		isJSON := pkg.IsJSON(body)
		var envMatched *models.Mock
		envMatches := 0
		for _, mock := range schemaMatched {
			mockBody := mock.Spec.HTTPReq.EffectiveBody()
			matched := false
			if isJSON && pkg.IsJSON([]byte(mockBody)) {
				matched = envrewrite.MatchJSONBody(ctx, []byte(mockBody), body)
			} else {
				_, matched = envrewrite.MatchValue(ctx, mockBody, reqBodyStr)
			}
			if matched && held(mock) {
				envMatched = mock
				envMatches++
			}
		}
		if envMatches == 1 {
			return true, envMatched
		}
	}

	// Second pass: noise-aware match for mocks with obfuscated values.
	// Pre-compute request-side properties once so we don't re-derive them per
	// candidate mock: JSON unmarshaling for the JSON-noise path, and the
	// form-encoded heuristic (which itself runs url.ParseQuery) for the
	// form-body path.
	reqBodyStr := string(body)
	isReqJSON := pkg.IsJSON(body)
	var reqData interface{}
	if isReqJSON {
		if err := json.Unmarshal(body, &reqData); err != nil {
			isReqJSON = false
		}
	}
	reqIsForm := !isReqJSON && looksLikeFormEncoded(reqBodyStr)

	for _, mock := range schemaMatched {
		nc := util.NewNoiseChecker(mock.Noise)
		if nc == nil {
			continue // no noise patterns → already checked in first pass
		}

		mockBody := mock.Spec.HTTPReq.EffectiveBody()

		// If the entire body is a single noisy value, auto-match
		// (schema match already filtered by URL, method, headers)
		if nc.IsNoisy(mockBody) && held(mock) {
			if ce := h.Logger.Check(zap.DebugLevel, "http mock matched"); ce != nil {
				ce.Write(zap.String("mock", mock.Name),
					zap.Float64("match_percentage", 100.0),
					zap.Int("noisy_fields_skipped", 1),
					zap.String("match_type", "exact_body_fully_noisy"))
			}
			return true, mock
		}

		// Form-encoded noise-aware comparison. Each "key=value" segment is
		// tested against the mock's noise patterns; a match wildcards that
		// segment. The remaining keys must be the same set on both sides
		// and each non-wildcarded value(s) must be byte-equal.
		if reqIsForm && looksLikeFormEncoded(mockBody) {
			if formBodiesMatchModuloNoise(mockBody, reqBodyStr, nc) && held(mock) {
				if ce := h.Logger.Check(zap.DebugLevel, "http mock matched"); ce != nil {
					ce.Write(zap.String("mock", mock.Name),
						zap.Float64("match_percentage", 100.0),
						zap.String("match_type", "exact_body_form_noise_aware"))
				}
				return true, mock
			}
			// Mock body is form-encoded — JSON path can't fire, skip to
			// the next mock.
			continue
		}

		// JSON-level comparison skipping noisy fields
		if !isReqJSON || !pkg.IsJSON([]byte(mockBody)) {
			continue
		}

		var mockData interface{}
		if err := json.Unmarshal([]byte(mockBody), &mockData); err != nil {
			continue
		}

		matched, total, noisy := util.JSONBodyMatchScore(mockData, reqData, nc)

		pct := 100.0
		if total > 0 {
			pct = float64(matched) / float64(total) * 100
		}
		if ce := h.Logger.Check(zap.DebugLevel, "http mock match score (noise-aware)"); ce != nil {
			ce.Write(zap.String("mock", mock.Name),
				zap.Int("matched_fields", matched),
				zap.Int("total_fields", total),
				zap.Int("noisy_fields_skipped", noisy),
				zap.Float64("match_percentage", pct))
		}

		if matched == total {
			// Verify the request has no extra non-noisy keys beyond
			// what the mock defines — otherwise this isn't truly exact.
			if !util.HasExtraNonNoisyKeys(mockData, reqData, nc) && held(mock) {
				return true, mock
			}
		}
	}

	return false, nil
}

// exactBodyChunkForRedactionCtx splits exact-body matching across Pass 1
// (byte-equal / unique env-rewrite), Pass 2 (noise-aware obfuscated/form/JSON
// mocks with Mock.Noise), and zero-redacted-slot un-noised mocks whose body
// matches canonically (reordered JSON or form-encoded/Unix-timestamp params).
// Keeping unnoisedLit separate lets Pass 2 never steal a literal-URL mock
// whose Mock.Noise is empty, without altering Pass 2 when no noised mock matches.
func (h *HTTP) exactBodyChunkForRedactionCtx(ctx context.Context, input *req, urlRes []*regexp.Regexp, schemaMatched []*models.Mock, held func(*models.Mock) bool) (pass1, pass2, unnoisedLit []*models.Mock) {
	for _, m := range schemaMatched {
		if m != nil && m.Spec.HTTPReq != nil {
			mb := m.Spec.HTTPReq.EffectiveBody()
			if len(mb) == len(input.body) && mb == string(input.body) {
				pass1 = append(pass1, m)
			}
		}
	}
	if len(pass1) > 0 {
		return pass1, nil, nil
	}
	reqBodyStr := string(input.body)
	if envrewrite.Active(ctx) {
		isJSON := pkg.IsJSON(input.body)
		var envHits []*models.Mock
		for _, m := range schemaMatched {
			if m == nil || m.Spec.HTTPReq == nil {
				continue
			}
			mockBody := m.Spec.HTTPReq.EffectiveBody()
			matched := false
			if isJSON && pkg.IsJSON([]byte(mockBody)) {
				matched = envrewrite.MatchJSONBody(ctx, []byte(mockBody), input.body)
			} else {
				_, matched = envrewrite.MatchValue(ctx, mockBody, reqBodyStr)
			}
			if matched && held(m) {
				envHits = append(envHits, m)
			}
		}
		if len(envHits) == 1 {
			return envHits, nil, nil
		}
	}
	isReqJSON := pkg.IsJSON(input.body)
	var reqData interface{}
	if isReqJSON {
		if err := json.Unmarshal(input.body, &reqData); err != nil {
			isReqJSON = false
		}
	}
	reqIsForm := !isReqJSON && looksLikeFormEncoded(reqBodyStr)
	for _, mock := range schemaMatched {
		if mock == nil || mock.Spec.HTTPReq == nil {
			continue
		}
		mockBody := mock.Spec.HTTPReq.EffectiveBody()
		nc := util.NewNoiseChecker(mock.Noise)
		if nc == nil {
			if httpURLRedactedSlots(input, mock, urlRes) == 0 {
				if reqIsForm && looksLikeFormEncoded(mockBody) {
					if formBodiesMatchModuloNoise(mockBody, reqBodyStr, nil) && held(mock) {
						unnoisedLit = append(unnoisedLit, mock)
					}
					continue
				}
				if isReqJSON && pkg.IsJSON([]byte(mockBody)) {
					var mockData interface{}
					if json.Unmarshal([]byte(mockBody), &mockData) == nil && reflect.DeepEqual(mockData, reqData) && held(mock) {
						unnoisedLit = append(unnoisedLit, mock)
					}
				}
			}
			continue
		}
		if nc.IsNoisy(mockBody) && held(mock) {
			pass2 = append(pass2, mock)
			continue
		}
		if reqIsForm && looksLikeFormEncoded(mockBody) {
			if formBodiesMatchModuloNoise(mockBody, reqBodyStr, nc) && held(mock) {
				pass2 = append(pass2, mock)
			}
			continue
		}
		if !isReqJSON || !pkg.IsJSON([]byte(mockBody)) {
			continue
		}
		var mockData interface{}
		if err := json.Unmarshal([]byte(mockBody), &mockData); err != nil {
			continue
		}
		matched, total, _ := util.JSONBodyMatchScore(mockData, reqData, nc)
		if matched == total && !util.HasExtraNonNoisyKeys(mockData, reqData, nc) && held(mock) {
			pass2 = append(pass2, mock)
		}
	}
	return nil, pass2, unnoisedLit
}

// exactBodyMatchesForRedactionCtx returns every mock in schemaMatched that
// matches input.body on the winning exact-body pass when URL redaction is
// active, including zero-slot un-noised canonical form/JSON peers whenever
// Pass 2 matched only redacted-URL (>0 slot) mocks.
func (h *HTTP) exactBodyMatchesForRedactionCtx(ctx context.Context, input *req, urlRes []*regexp.Regexp, schemaMatched []*models.Mock, held func(*models.Mock) bool) []*models.Mock {
	pass1, pass2, unnoisedLit := h.exactBodyChunkForRedactionCtx(ctx, input, urlRes, schemaMatched, held)
	if len(pass1) > 0 {
		return pass1
	}
	if len(pass2) == 0 {
		return nil
	}
	if len(unnoisedLit) > 0 {
		if _, minSlots := preferFewerRedactedURLFits(input, pass2, urlRes); minSlots > 0 {
			return append(pass2, unnoisedLit...)
		}
	}
	return pass2
}

// bodyMatch reports whether the call's body reqBody has every top-level key
// of mock's recorded body. A body that does not read as a JSON object is
// logged by its size alone.
func (h *HTTP) bodyMatch(mock *models.Mock, reqBody []byte) (bool, error) {
	mockBody := mock.Spec.HTTPReq.EffectiveBodyBytes()
	var mockData map[string]any
	var reqData map[string]any
	err := json.Unmarshal(mockBody, &mockData)
	if err != nil {
		// Sizes only, here and below: a body is the application's data.
		utils.LogError(h.Logger, err, "failed to unmarshal the mock request body", zap.Int("body_bytes", len(mockBody)))
		return false, err
	}
	err = json.Unmarshal(reqBody, &reqData)
	if err != nil {
		utils.LogError(h.Logger, err, "failed to unmarshal the request body", zap.Int("body_bytes", len(reqBody)))
		return false, err
	}

	for key := range mockData {
		_, exists := reqData[key]
		if !exists {
			return false, nil
		}
	}
	return true, nil
}

// PerformBodyMatch Perform body match for JSON data. A reqBody that does
// not read as a JSON object is logged by its size alone.
func (h *HTTP) PerformBodyMatch(ctx context.Context, schemaMatched []*models.Mock, reqBody []byte) ([]*models.Mock, error) {
	h.Logger.Debug("Performing schema match for body")

	// Log all mock names in a single line for better readability
	if ce := h.Logger.Check(zap.DebugLevel, "mocks under consideration for PerformBodyMatch function"); ce != nil {
		ce.Write(zap.Strings("mock names", mockNamesOf(schemaMatched)))
	}

	var bodyMatched []*models.Mock
	for _, mock := range schemaMatched {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		ok, err := h.bodyMatch(mock, reqBody)
		if err != nil {
			h.Logger.Error("failed to do schema matching on request body", zap.Error(err))
			break
		}

		if ok {
			bodyMatched = append(bodyMatched, mock)
			if ce := h.Logger.Check(zap.DebugLevel, "found a mock with body schema match"); ce != nil {
				ce.Write(zap.String("mock name", mock.Name))
			}
		}
	}

	if ce := h.Logger.Check(zap.DebugLevel, "http mock body key match results"); ce != nil {
		ce.Write(zap.Int("body_key_matched", len(bodyMatched)),
			zap.Int("schema_matched", len(schemaMatched)))
	}

	return bodyMatched, nil
}

// parseMediaTypes splits a (possibly comma-joined) Content-Type header
// value into individual media types using mime.ParseMediaType. Malformed
// entries are skipped so that a single non-conformant value (e.g. a
// trailing semicolon or vendor quirk) does not prevent matching on the
// remaining valid types.
func parseMediaTypes(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		ct := strings.TrimSpace(part)
		if ct == "" {
			continue
		}
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt == "" {
			continue
		}
		out = append(out, mt)
	}
	return out
}

// mediaTypesRefused reports whether the schema phase refuses a recording for
// a call by the media types their Content-Types name (rec, live): the two
// share none (a side that names none that parses shares none).
func mediaTypesRefused(rec, live []string) bool {
	return !mediaTypesOverlap(rec, live)
}

// schemaTypeDiffs are the differences in Content-Type and body type the
// schema phase refuses a recording on (SchemaMatch), which no keploy.yml noise
// changes: a Content-Type both sides send whose media types the phase
// refuses, and a body whose type (pkg.GuessContentType, as MatchBodyType
// reads it) is another.
func (h *HTTP) schemaTypeDiffs(rec *models.HTTPReq, live http.Header, liveBody []byte) []models.MockFieldDiff {
	var out []models.MockFieldDiff
	liveCT := live.Values("Content-Type")
	if recCT := rec.Header["Content-Type"]; recCT != "" && len(liveCT) > 0 &&
		mediaTypesRefused(parseMediaTypes(recCT), parseMediaTypes(strings.Join(liveCT, ","))) {
		out = append(out, models.MockFieldDiff{Path: "header.Content-Type", Kind: models.DiffKindValueChanged, Expected: recCT, Actual: strings.Join(liveCT, ",")})
	}
	recBody := rec.EffectiveBody()
	if !h.MatchBodyType(recBody, liveBody) {
		out = append(out, models.MockFieldDiff{Path: "body", Kind: models.DiffKindTypeChanged,
			Expected: string(pkg.GuessContentType([]byte(recBody))), Actual: string(pkg.GuessContentType(liveBody))})
	}
	return out
}

// mediaTypesOverlap returns true if any media type in a matches any in b
// (case-insensitive).
func mediaTypesOverlap(a, b []string) bool {
	for _, ma := range a {
		for _, mb := range b {
			if strings.EqualFold(ma, mb) {
				return true
			}
		}
	}
	return false
}

// looksLikeFormEncoded heuristically classifies body as application/
// x-www-form-urlencoded payload. Used by the noise-aware ExactBodyMatch
// pass to decide whether to take the form-segment path. Heuristic mirrors
// the secret masker's same-named helper: must contain '=', must not
// start with a JSON or XML marker, and must parse via url.ParseQuery.
func looksLikeFormEncoded(body string) bool {
	if !strings.Contains(body, "=") {
		return false
	}
	trimmed := strings.TrimSpace(body)
	if len(trimmed) > 0 && (trimmed[0] == '<' || trimmed[0] == '{' || trimmed[0] == '[') {
		return false
	}
	_, err := url.ParseQuery(body)
	return err == nil
}

// valueHasUnixTimestamp reports whether s contains a decimal run that looks
// like a modern unix timestamp — 10 digits in [1_500_000_000, 2_500_000_000]
// (seconds, 2017-07-14 → 2049-03-22) or 13 digits in
// [1_500_000_000_000, 2_500_000_000_000] (milliseconds, same range). Used
// by formBodiesMatchModuloNoise to wildcard form segments whose value
// embeds a record-time timestamp the recorder didn't tag as noise.
//
// The 10/13-digit gate is deliberate: 11- and 12-digit runs (e.g. 12-digit
// AWS account IDs) are not plausible unix timestamps in either unit and
// must not be wildcarded.
func valueHasUnixTimestamp(s string) bool {
	const (
		secMin uint64 = 1_500_000_000
		secMax uint64 = 2_500_000_000
		msMin  uint64 = 1_500_000_000_000
		msMax  uint64 = 2_500_000_000_000
	)
	n := len(s)
	for i := 0; i < n; {
		if s[i] < '0' || s[i] > '9' {
			i++
			continue
		}
		j := i
		for j < n && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		runLen := j - i
		if runLen == 10 || runLen == 13 {
			var v uint64
			for k := i; k < j; k++ {
				v = v*10 + uint64(s[k]-'0')
			}
			if runLen == 10 && v >= secMin && v <= secMax {
				return true
			}
			if runLen == 13 && v >= msMin && v <= msMax {
				return true
			}
		}
		i = j
	}
	return false
}

// formBodiesMatchModuloNoise compares two form-encoded bodies treating any
// individual "key=value" segment that matches a Mock.Noise regex as a
// wildcard. Noise is evaluated *per occurrence*, not per key: a body like
// `a=NOISY&a=2` keeps the second 'a' occurrence as a non-noisy, must-match
// value even though the first occurrence is wildcarded.
//
// Match semantics: for every key, collect the ordered list of non-noisy
// values on each side. Both sides must declare the same key set (modulo
// keys whose every occurrence is noisy and absent on the other side), and
// the surviving non-noisy values for each key must match byte-for-byte in
// order.
//
// Splitting is done on raw bytes (Split on '&', IndexByte on '=') rather
// than via url.ParseQuery so the segment passed to nc.IsNoisy carries the
// same URL-encoded form the obfuscator's formKeyNoiseRegex anchored on
// (^<raw_key>=[^&]+$).
func formBodiesMatchModuloNoise(mockBody, reqBody string, nc *util.NoiseChecker) bool {
	// nonNoisyByKey returns, per key, the ordered list of values whose
	// "key=value" segment does NOT match any noise pattern. Keys whose
	// every occurrence is noisy still appear in the map (with a nil/empty
	// slice) so the cross-side presence check treats them as "declared
	// but fully wildcarded" rather than missing.
	nonNoisyByKey := func(body string) map[string][]string {
		out := make(map[string][]string)
		if body == "" {
			return out
		}
		for _, seg := range strings.Split(body, "&") {
			if seg == "" {
				continue
			}
			eqIdx := strings.IndexByte(seg, '=')
			var key, val string
			if eqIdx < 0 {
				key = seg
			} else {
				key = seg[:eqIdx]
				val = seg[eqIdx+1:]
			}
			if _, exists := out[key]; !exists {
				out[key] = nil
			}
			if nc != nil && nc.IsNoisy(key+"="+val) {
				continue
			}
			// Stop-gap until the recorder emits explicit noise patterns
			// for rotating-timestamp keys (botocore RoleSessionName,
			// OAuth nonces, …): wildcard any segment whose value
			// embeds a modern unix timestamp. valueHasUnixTimestamp's
			// digit-width gate (10 or 13 only) keeps 12-digit AWS
			// account IDs out of scope.
			if valueHasUnixTimestamp(val) {
				continue
			}
			out[key] = append(out[key], val)
		}
		return out
	}
	sliceEqual := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}

	mockKV := nonNoisyByKey(mockBody)
	reqKV := nonNoisyByKey(reqBody)

	// Cross-check both directions: same declared key set, same non-noisy
	// values per key in order. A key that is fully wildcarded on the mock
	// side (every occurrence noisy → entry present, slice empty) still
	// requires the request to declare the key; the inverse holds too. This
	// prevents a permissive mock from silently absorbing requests that
	// omit or add a non-noisy key.
	for k, mv := range mockKV {
		rv, ok := reqKV[k]
		if !ok {
			return false
		}
		if !sliceEqual(mv, rv) {
			return false
		}
	}
	for k := range reqKV {
		if _, ok := mockKV[k]; !ok {
			return false
		}
	}
	return true
}

// claim takes the matched mock m for this request: it loads m's response
// (withResponse), then records the match (updateMock), which consumes a
// per-test mock. Loading comes first so that a response that cannot be loaded
// leaves the mock unconsumed rather than reported as served. It returns the
// mock to serve, m or a copy of it with the response loaded, and claimed=false
// when another connection took m first.
func (h *HTTP) claim(ctx context.Context, m *models.Mock, mockDb integrations.MockMemDb, detectedNoise map[string][]string, bindings map[string]string) (served *models.Mock, claimed bool, err error) {
	// If the caller canceled between choice and claim, never consume the
	// recording.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if allow := beforeClaimHook(ctx); allow != nil && !allow(m) {
		return nil, false, errClaimPreempted
	}
	if !httpFinalMayServe(ctx, mockDb, nil, m, nil) {
		return nil, false, errMayServeRefused
	}
	served, err = withResponse(m)
	if err != nil {
		return nil, false, err
	}
	if !h.updateMock(ctx, m, mockDb, detectedNoise) {
		return nil, false, nil
	}
	// If this non-own write was claimed from the ShapeBucketIndex, keep its
	// reservation live in httpBucketWriteClaimsFor for the remainder of the
	// staging so LifetimeSession/worker writes (which MockManager does not
	// insert into m.spent) are never re-picked on the next renewal call.
	if m != nil && m.Name != "" && !isReadOnlyHTTPMock(m) && isBucketNarrowed(ctx) && !isBucketRepeatableRead(ctx) && !integrations.OwnedByOpenTest(mockDb, m) {
		_ = httpBucketWriteClaimsFor(mockDb).tryReserve(m.Name)
	}
	bumpHTTPRefusalCacheVersion(mockDb)
	// Honor request→response correlations: render the live values captured from
	// this request into the served response (on a copy; never the pooled mock).
	served = renderCorrelations(served, bindings)
	return served, true, nil
}

// updateMock processes the matched mock based on its Lifetime.
// Per-test mocks are CONSUMED on match (DeleteFilteredMock); session /
// connection mocks are RETAINED and updated in place (UpdateUnFilteredMock).
// See the MySQL equivalent in replayer/match.go for the pre- vs post-
// Phase-2 routing rationale.
//
// Concurrency: matchedMock is a pointer handed out of the shared mock
// pool. Two requests matching the same session-lifetime mock receive
// the SAME pointer; mutating matchedMock.TestModeInfo in place races
// with the other goroutine's read of that same struct (proxy-stress-
// test surfaced this under -race as "DATA RACE during replay" on
// match.go:723-725). We build a fresh copy, mutate the copy, and pass
// (old=matchedMock, new=&updatedMock) to the mock DB — which already
// takes treesMu internally to swap the pointer atomically.
func (h *HTTP) updateMock(ctx context.Context, matchedMock *models.Mock, mockDb integrations.MockMemDb, detectedNoise map[string][]string) bool {
	return h.consumeWith(ctx, matchedMock, mockDb, func(spec *models.MockSpec) {
		if len(detectedNoise) > 0 {
			mocknoise.AttachAutoLearnedNoise(spec, detectedNoise)
		}
	})
}

// consumeWith is updateMock with what this match attaches to the consumed
// mock's state written by attach, onto the copies it hands the mock DB
// (never the shared pooled mock): detected noise, or what the learn step
// learned.
//
// What it consumes is told to the learn step as served in this connection's
// request (integrations.ServingIn), so a request aloft on another connection
// that reads no recording leaves this one's serve in F's order.
func (h *HTTP) consumeWith(ctx context.Context, matchedMock *models.Mock, mockDb integrations.MockMemDb, attach func(spec *models.MockSpec)) bool {
	if ctx != nil && ctx.Err() != nil {
		// Single write-rule fence across claim, serveVariables, and
		// claimLearned so a canceled call never consumes a recording.
		return false
	}
	origDb := mockDb
	if integrations.WindowKindActive(mockDb, models.HTTP) {
		_ = integrations.AdmitWindowMock(mockDb, matchedMock)
	}
	mockDb = integrations.ServingIn(ctx, mockDb)
	updatedMock := *matchedMock
	updatedMock.TestModeInfo.IsFiltered = false
	updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()

	// Attach any request-body noise detected this match onto a FRESH map on the
	// copy (never the shared pooled mock's map — see the concurrency note above).
	// flagMockAsUsed reads updatedMock.Spec.ReqBodyNoise to carry it out on the
	// MockState; mockdb.UpdateMocks persists it. Stored on the kind-agnostic
	// MockSpec.ReqBodyNoise, same as every other parser.
	attach(&updatedMock.Spec)

	lifetime := updatedMock.TestModeInfo.Lifetime
	rawConfig := false
	if updatedMock.Spec.Metadata != nil {
		rawConfig = updatedMock.Spec.Metadata["type"] == "config"
	}
	isSessionOrConnection := lifetime == models.LifetimeSession ||
		lifetime == models.LifetimeConnection ||
		(lifetime == models.LifetimePerTest && rawConfig)

	if isOpenAtStop(matchedMock) {
		// An open-at-stop hold mock is never evicted when served so a watch
		// that times out and re-arms during the same test or a later test
		// still matches and holds; MarkMockAsUsed / UpdateUnFilteredMock still
		// records consumption so --remove-unused-mocks keeps it and
		// FaultsServed reports it.
		used := *matchedMock
		attach(&used.Spec)
		if mockDb.MarkMockAsUsed(used) {
			return true
		}
		return mockDb.UpdateUnFilteredMock(matchedMock, &updatedMock)
	}
	hadNoiseTop := len(matchedMock.Spec.ReqBodyNoise)
	hasNewNoiseTop := len(updatedMock.Spec.ReqBodyNoise) > hadNoiseTop
	isMarkedRepeatableRead := !hasNewNoiseTop &&
		!integrations.OwnedByOpenTest(origDb, matchedMock) &&
		!integrations.OwnRepeat(origDb) &&
		!integrations.RefusesAnswer(origDb, matchedMock) &&
		integrations.IsOutsideEveryTestRecording(origDb, matchedMock) &&
		(isReadOnlyOrLookupHTTPMock(matchedMock) || isHTTPDataFreeResp(matchedMock)) &&
		(len(matchedMock.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(matchedMock))

	if isSessionOrConnection {
		hasNewNoise := hasNewNoiseTop
		if ((isBucketRepeatableRead(ctx) && (!hasNewNoise || isReadOnlyOrLookupHTTPMock(matchedMock) || isHTTPDataFreeResp(matchedMock))) || isMarkedRepeatableRead || (!hasNewNoise && isReadOnlyOrLookupHTTPMock(matchedMock) && matchedMock.TestModeInfo.Consume == models.ConsumeCursorSaturate && integrations.IsRecordingUsed(origDb, matchedMock) && !integrations.OwnRepeat(origDb) && !integrations.RefusesAnswer(origDb, matchedMock))) && (isReadOnlyOrLookupHTTPMock(matchedMock) || isHTTPDataFreeResp(matchedMock) || matchedMock.TestModeInfo.Consume == models.ConsumeReuse || matchedMock.TestModeInfo.Lifetime == models.LifetimeSession) && !integrations.OwnedByOpenTest(origDb, matchedMock) {
			used := *matchedMock
			attach(&used.Spec)
			if integrations.IsRecordingUsed(origDb, matchedMock) || mockDb.MarkMockAsUsed(used) || integrations.IsRecordingUsed(origDb, matchedMock) {
				return true
			}
		}
		var srKind sessionRevisionByKindReader
		var baseStore integrations.MockMemDb
		var prevKindRev uint64
		if !hasNewNoise {
			if raw := ctx.Value(storeBaseKey{}); raw != nil {
				if bs, ok := raw.(integrations.MockMemDb); ok {
					baseStore = bs
					if sr, okSR := bs.(sessionRevisionByKindReader); okSR {
						srKind = sr
						prevKindRev = sr.SessionRevisionByKind(models.HTTP)
					}
				}
			}
		}
		updated := mockDb.UpdateUnFilteredMock(matchedMock, &updatedMock)
		if !updated && isBucketNarrowed(ctx) && !integrations.OwnedByOpenTest(origDb, matchedMock) &&
			integrations.IsOutsideEveryTestRecording(origDb, matchedMock) &&
			!integrations.RefusesAnswer(origDb, matchedMock) && !integrations.IsRecordingUsed(origDb, matchedMock) {
			// Bucket-narrowed off-heap / fresh-decoded outside-every-test session
			// write (e.g. background lock renewal past an open test's own pool):
			// mark it used once when the store does not refuse it.
			used := *matchedMock
			attach(&used.Spec)
			if mockDb.MarkMockAsUsed(used) {
				updated = true
			}
		}
		if !updated && (!hasNewNoise || isReadOnlyOrLookupHTTPMock(matchedMock)) && (isBucketRepeatableRead(ctx) || (isBucketNarrowed(ctx) && isReadOnlyOrLookupHTTPMock(matchedMock))) &&
			!integrations.OwnedByOpenTest(origDb, matchedMock) &&
			!integrations.OwnRepeat(origDb) &&
			!integrations.RefusesAnswer(origDb, matchedMock) &&
			integrations.IsOutsideEveryTestRecording(origDb, matchedMock) {
			// Concurrent repeatable outside GET losing UpdateUnFilteredMock to
			// a sibling serving the same recording is never a miss.
			// Check origDb (before ServingIn wrapping) for IsRecordingUsed.
			used := *matchedMock
			attach(&used.Spec)
			if mockDb.MarkMockAsUsed(used) ||
				(!integrations.OwnRepeat(origDb) && !integrations.RefusesAnswer(origDb, matchedMock) && integrations.IsRecordingUsed(origDb, matchedMock)) {
				updated = true
			}
		}
		if updated {
			if hasNewNoise {
				h.learnIx.skip.release(nil)
				h.uniformKeyed.release(nil)
			} else if srKind != nil {
				nextKindRev := srKind.SessionRevisionByKind(models.HTTP)
				h.learnIx.skip.noteCleanSessionUpdate(baseStore, prevKindRev, nextKindRev)
				h.uniformKeyed.noteCleanSessionUpdate(baseStore, prevKindRev, nextKindRev)
			}
		}
		return updated
	}
	// A per-test recording of a stateful dependency, as a recorder that states
	// lifetimes writes it (ConsumeCursorSaturate). Message deliveries (e.g.
	// SQS ReceiveMessage with Messages) are single-consume events and must
	// never take the keeping/cursor-saturate path.
	if lifetime == models.LifetimePerTest && updatedMock.TestModeInfo.Consume == models.ConsumeCursorSaturate && matchedMock.StatesLifetime() && !models.IsMessageDelivery(matchedMock) {
		used := *matchedMock
		attach(&used.Spec)
		// No open test's own (openTestOwner: no test is open, or every test
		// may be served it): served as a reusable recording is, marked used
		// and neither consumed nor kept, so whichever call comes next may be
		// served it too.
		if !ownedBy(ctx)(matchedMock) {
			if mockDb.MarkMockAsUsed(used) {
				return true
			}
			return isBucketRepeatableRead(ctx) &&
				!integrations.OwnRepeat(origDb) &&
				!integrations.RefusesAnswer(origDb, matchedMock) &&
				integrations.IsRecordingUsed(origDb, matchedMock)
		}
		// The open test's own, matched byte for byte by the exact-body pass,
		// with stateful mocks on: the cursor that picked it advances, and it
		// is kept, so the test's byte-identical repeats of the request are
		// served the next recording and then the last one again. It is
		// marked used, so it counts as consumed, and kept (KeepForRepeats),
		// so no pass that matches a different request serves it again. A
		// match by any other pass consumes it below, as a per-test mock is.
		stateful, _ := ctx.Value(statefulMocksKey{}).(bool)
		if exactBody, _ := ctx.Value(keepForRepeatsKey{}).(bool); stateful && exactBody {
			if isIDVaried, _ := ctx.Value(idVariedKey{}).(bool); isIDVaried && matchedMock.Name != "" &&
				!integrations.IsOutsideEveryTestRecording(origDb, matchedMock) &&
				matchedMock.TestModeInfo.Consume != models.ConsumeReuse {
				if claims := httpBucketWriteClaimsFor(origDb); claims != nil && !claims.tryReserve("own-keep:"+matchedMock.Name) {
					return false
				}
			}
			if !mockDb.MarkMockAsUsed(used) {
				return false
			}
			integrations.KeepForRepeats(mockDb, matchedMock.Name)
			return true
		}
	}
	// Per-test: consume via DeleteFilteredMock, with fallback to
	// UpdateUnFilteredMock for mocks staged into the session pool
	// during the initial pre-first-test window.
	//
	// DeleteFilteredMock keys the tree lookup on TestModeInfo, so the
	// delete-key mock MUST keep the original (unmutated) TestModeInfo —
	// we pass a copy that retains it but carries the detected noise on a
	// fresh MockSpec.ReqBodyNoise map, so flagMockAsUsed reports the noise on
	// the consumed per-test mock (it would otherwise be lost: the original
	// matchedMock has no noise, and updatedMock's mutated TestModeInfo wouldn't
	// match the tree node).
	deleteMock := *matchedMock
	attach(&deleteMock.Spec)
	if isMarkedRepeatableRead {
		if integrations.IsRecordingUsed(origDb, matchedMock) || mockDb.MarkMockAsUsed(deleteMock) || integrations.IsRecordingUsed(origDb, matchedMock) {
			return true
		}
	}
	if !isSingleUseOwnClaim(ctx) &&
		isBucketRepeatableRead(ctx) &&
		(isReadOnlyOrLookupHTTPMock(matchedMock) || isHTTPDataFreeResp(matchedMock)) &&
		!integrations.OwnRepeat(origDb) &&
		!integrations.RefusesAnswer(origDb, matchedMock) {
		if integrations.IsRecordingUsed(origDb, matchedMock) || mockDb.MarkMockAsUsed(deleteMock) || integrations.IsRecordingUsed(origDb, matchedMock) {
			return true
		}
	}
	if mockDb.DeleteFilteredMock(deleteMock) {
		return true
	}
	if mockDb.UpdateUnFilteredMock(matchedMock, &updatedMock) {
		return true
	}
	// Bucket-narrowed off-heap / cross-pause outside-every-test recording
	// hydrated outside the active filtered/unfiltered trees: mark it used once
	// when the store does not refuse it and it has not already been spent.
	if isBucketNarrowed(ctx) && !integrations.OwnedByOpenTest(origDb, matchedMock) &&
		integrations.IsOutsideEveryTestRecording(origDb, matchedMock) &&
		!integrations.RefusesAnswer(origDb, matchedMock) && !integrations.IsRecordingUsed(origDb, matchedMock) {
		if mockDb.MarkMockAsUsed(deleteMock) {
			return true
		}
	}
	if !isSingleUseOwnClaim(ctx) &&
		isBucketRepeatableRead(ctx) &&
		!integrations.OwnedByOpenTest(origDb, matchedMock) &&
		!integrations.OwnRepeat(origDb) &&
		!integrations.RefusesAnswer(origDb, matchedMock) &&
		integrations.IsOutsideEveryTestRecording(origDb, matchedMock) &&
		len(updatedMock.Spec.ReqBodyNoise) == len(matchedMock.Spec.ReqBodyNoise) {
		// Outside-every-test HTTP GET recorded with LifetimePerTest staged in
		// the unfiltered pool: concurrent repeatable callers racing on the
		// same recording must never lose their answer.
		// Check origDb (before ServingIn wrapping) for IsRecordingUsed.
		if mockDb.MarkMockAsUsed(deleteMock) ||
			(!integrations.OwnRepeat(origDb) && !integrations.RefusesAnswer(origDb, matchedMock) && integrations.IsRecordingUsed(origDb, matchedMock)) {
			return true
		}
	}
	return false
}

// filterStrictNoiseMatches enforces strict request-body matching on the
// replay path: it keeps only the candidates that are recordings of this very
// call, those whose recorded body is the call's outside the known-noise set
// (configured global/user body noise and anything the mock learned, a
// learned path still held to its type), compared both ways and whole
// (mocknoise.SameCallDrift, as sameCallBodies compares them). A field only
// the call holds, a field only the recording holds, an unmarked value or type
// that changed, or an array with another element or length drops the
// candidate, so a changed-but-unmarked input fails the match instead of
// being served another call's recording as the call's own. A candidate with
// no learned noise passes only so too: only fields explicitly marked as
// noise may differ.
//
// Each recording's body is read whole once (ownRead.json), the call's
// (live) once per match; the drift names the offending field path(s) for the rejection log, and the
// miss's report names them as JSONBodyDiffs reads them.
func (h *HTTP) filterStrictNoiseMatches(candidates []*models.Mock, live *mocknoise.JSONBody, userBodyNoise map[string][]string) []*models.Mock {
	var kept []*models.Mock
	for _, m := range candidates {
		recorded, ok := h.ownBodies.read(m)
		drift := mocknoise.SameCallDrift(httpNoiseAdapter{}, m, recorded.json(), ok, live, userBodyNoise)
		if len(drift) == 0 {
			kept = append(kept, m)
			continue
		}
		if ce := h.Logger.Check(zap.DebugLevel, "strict req-body match rejected mock: non-noise field drift"); ce != nil {
			// The drifted fields by their shape: a body's keys can be
			// values (a session id); never the patterns or values.
			ce.Write(zap.String("mock name", m.Name), zap.Strings("drift", models.FieldShapes(slices.Sorted(maps.Keys(drift)))))
		}
	}
	return kept
}

// stripBodyPrefix returns a copy of the noise map with the leading "body."
// trimmed from each key, so the keys align with the matcher's root-relative
// path convention used by ChangedJSONFieldPaths.
func stripBodyPrefix(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[strings.TrimPrefix(k, "body.")] = v
	}
	return out
}

// isFormURLEncoded reports whether the request Content-Type is
// application/x-www-form-urlencoded.
func isFormURLEncoded(header map[string]string) bool {
	for k, v := range header {
		if strings.EqualFold(k, "Content-Type") &&
			strings.Contains(strings.ToLower(v), "application/x-www-form-urlencoded") {
			return true
		}
	}
	return false
}

// obfuscatedKey reports whether one of a recorded form key's raw values is in
// a "key=value" segment the obfuscator's patterns match: per occurrence, on
// the full raw segment, as Mock.Noise is read for form bodies.
func obfuscatedKey(rawKey string, mv []string, isObfuscated func(string) bool) bool {
	for _, v := range mv {
		if isObfuscated(rawKey + "=" + v) {
			return true
		}
	}
	return false
}

// unobfuscated are the raw form values of mv the obfuscator did not redact,
// in their order: each value it redacts matches a pattern of its own, as
// it reads decoded.
func unobfuscated(mv []string, isObfuscated func(string) bool) []string {
	var out []string
	for _, v := range mv {
		// A value that does not unescape reads "", which no value the
		// obfuscator redacted is.
		if d, _ := url.QueryUnescape(v); !isObfuscated(d) {
			out = append(out, v)
		}
	}
	return out
}

// formReqBodyNoise diffs two form-encoded bodies key-by-key and returns the
// drifted/removed keys as body.<key> field-path noise. Keys covered by the
// obfuscator value-regexes are skipped, and so are keys known with no
// patterns. A key known with patterns is skipped only when both bodies hold
// it and each of its values, on each side, matches one (formValuesMatch):
// otherwise its values are compared. The entry with patterns that decides a
// key is found as the strict comparison and PatternDrift find it
// (formGuards: on the decoded key, without case, whole fields at any depth).
// Such a key is read on both sides by its decoded key, raw spellings that
// decode alike as one key, their values read in body order and compared as
// the strict comparison compares them (sameFormValues: decoded, in any
// order, where both bodies parse), and its drift is named by it, which
// PatternDrift's filter reads. Any other key is read by its raw text and its
// raw values are compared in order, as before. It is skipped where an entry
// with no patterns names it, as written or by its decoded key as the strict
// comparison reads it (formKeyExcused: keploy.yml writes a key in any case,
// and keploy reads it in lower case). byName names its drift by its decoded
// key (formKeyName), as the strict comparison names a field, so an entry
// naming that drift excuses the key; else as written, as before.
func formReqBodyNoise(mockBody, reqBody string, known map[string][]string, isObfuscated func(string) bool, byName bool) map[string][]string {
	// Split on raw bytes (Split on '&', IndexByte on '=') rather than via
	// url.ParseQuery so the "key=value" segment handed to isObfuscated carries
	// the same URL-encoded form the obfuscator's formKeyNoiseRegex anchored on
	// (^<raw_key>=[^&]+$) — exactly as formBodiesMatchModuloNoise does. Passing
	// only the decoded value here would never match a key-anchored regex, so
	// obfuscated form fields would be wrongly re-flagged as schema noise.
	// The raw values of each key, in body order, the key as name gives it.
	rawValuesByKey := func(body string, name func(string) string) map[string][]string {
		out := map[string][]string{}
		for _, seg := range strings.Split(body, "&") {
			if seg == "" {
				continue
			}
			key, val := seg, ""
			if i := strings.IndexByte(seg, '='); i >= 0 {
				key, val = seg[:i], seg[i+1:]
			}
			out[name(key)] = append(out[name(key)], val)
		}
		return out
	}
	asWritten := func(k string) string { return k }
	mockVals := rawValuesByKey(mockBody, asWritten)
	reqVals := rawValuesByKey(reqBody, asWritten)
	// By decoded key, built for the first key an entry with patterns guards.
	var mockByName, reqByName map[string][]string
	if isObfuscated == nil {
		isObfuscated = func(string) bool { return false } // no value-regex noise on the mock
	}

	guards := formGuards(known)
	excused := formKeyExcused(known)
	read := map[string]bool{} // decoded keys a guarded key was read under
	out := map[string][]string{}
	for rawKey, mv := range mockVals {
		key := "body." + rawKey
		pats, ok := known[key]
		rv, inLive := reqVals[rawKey]
		gp := guards(rawKey)
		if len(gp) > 0 {
			name := formKeyName(rawKey)
			if read[name] {
				continue
			}
			read[name] = true
			if mockByName == nil {
				mockByName, reqByName = rawValuesByKey(mockBody, formKeyName), rawValuesByKey(reqBody, formKeyName)
			}
			pats, ok, key = gp, true, "body."+name
			mv = mockByName[name]
			rv, inLive = reqByName[name]
		} else if byName {
			key = "body." + formKeyName(rawKey)
		}
		if ok && len(pats) == 0 || excused(rawKey, false) {
			continue
		}
		if len(pats) > 0 {
			// The patterns decide the key, before the obfuscator's
			// exclusion: a recorded value it redacted is not held to them
			// (it matches a pattern of its own), the key's other recorded
			// values and the live ones are.
			if inLive && formValuesMatch(unobfuscated(mv, isObfuscated), pats) && formValuesMatch(rv, pats) {
				continue
			}
		} else if obfuscatedKey(rawKey, mv, isObfuscated) {
			continue
		}
		if !inLive {
			out[key] = []string{} // key dropped on replay
			continue
		}
		if len(gp) > 0 {
			// A key the patterns guard is compared as the strict
			// comparison compares it, so a miss and the switch agree.
			if !sameFormValues(mv, rv, mockBody, reqBody) {
				out[key] = []string{} // value drifted
			}
			continue
		}
		// Compare occurrences element-wise (order-sensitive) rather than
		// joining: a join is lossy when values embed the separator or the
		// repeated-key cardinality differs (["a","bc"] vs ["a,bc"]), which
		// would miss or falsely report drift. Mirrors formBodiesMatchModuloNoise.
		drifted := len(rv) != len(mv)
		for i := 0; !drifted && i < len(mv); i++ {
			if rv[i] != mv[i] {
				drifted = true
			}
		}
		if drifted {
			out[key] = []string{} // value drifted
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sameFormValues reports whether a form key's raw values a, of the form
// body rec, and b, of live, are the same values as the strict comparison
// reads them (formDiffs). Where url.ParseQuery reads both bodies, they are
// compared as the application sent them (URL-decoded), in any order
// (sameMembers): a value escaped another way ("+" or "%20" for a space) or a
// repeated key's values in another order are the same values. Otherwise
// (the strict comparison reads such a body, changed, as changed whole) they
// are the same only as written, in order.
func sameFormValues(a, b []string, rec, live string) bool {
	if slices.Equal(a, b) {
		return true
	}
	return formParses(rec) && formParses(live) && sameMembers(decodedFormValues(a), decodedFormValues(b))
}

// decodedFormValues are raw form values of a body url.ParseQuery reads,
// URL-decoded (each does), in their order.
func decodedFormValues(raw []string) []string {
	out := make([]string, len(raw))
	for i, v := range raw {
		out[i], _ = url.QueryUnescape(v)
	}
	return out
}

// formParses reports whether url.ParseQuery reads body, as the strict
// comparison reads a form; it does not where, for example, a segment holds
// a ';', a key or a value does not decode, or the body holds more
// parameters than it reads.
func formParses(body string) bool {
	_, err := url.ParseQuery(body)
	return err == nil
}

// formGuards returns, for a raw form key, the patterns of the entry of known
// ("body."-prefixed) that names its decoded key as matcher.NoiseLookup reads
// it; none where no entry does, or the one that does has none (an entry with
// none is read by its exact key, as before).
func formGuards(known map[string][]string) func(rawKey string) []string {
	for _, pats := range known {
		if len(pats) > 0 {
			lookup := matcher.NewNoiseLookup(stripBodyPrefix(known))
			return func(rawKey string) []string {
				pats, _ := lookup.Patterns(formKeyName(rawKey))
				return pats
			}
		}
	}
	return func(string) []string { return nil }
}

// formKeyExcused returns, for a raw form key, whether an entry of known
// ("body."-prefixed) with no patterns names its decoded key as the strict
// comparison's formDiffs reads it (matcher.NoiseLookup: without case, whole
// fields at any depth), so the key is no drift whatever it holds. For a key
// only the live body holds (added), that entry must not name id keys, as
// NoiseLookup.CoversAdded reads it: one that does speaks for the recorded
// keys.
func formKeyExcused(known map[string][]string) func(rawKey string, added bool) bool {
	lookup := matcher.NewNoiseLookup(stripBodyPrefix(known))
	return func(rawKey string, added bool) bool {
		if added {
			return lookup.CoversAdded(formKeyName(rawKey))
		}
		return lookup.Covers(formKeyName(rawKey), "", false)
	}
}

// formKeyName is a raw form key as the application named it (URL-decoded),
// or as written when it does not decode.
func formKeyName(rawKey string) string {
	if d, err := url.QueryUnescape(rawKey); err == nil {
		return d
	}
	return rawKey
}

// formValuesMatch reports whether each of a form key's raw values, read as
// the application sent it (URL-decoded), matches one of patterns. A pattern
// that does not compile matches nothing.
func formValuesMatch(raw []string, patterns []string) bool {
	for _, v := range raw {
		if d, err := url.QueryUnescape(v); err == nil {
			v = d
		}
		if ok, _ := matcher.MatchesAnyRegex(v, patterns); !ok {
			return false
		}
	}
	return true
}

// mergeReqBodyNoise returns a fresh map combining existing and newly-detected
// request-body noise. Existing entries win on key collision (noise is
// monotonic — once a field is flagged it stays flagged), and every slice is
// copied so the result shares no backing storage with its inputs. It delegates
// to the shared schema-noise engine so HTTP, Pulsar and the on-disk persistence
// all merge learned noise through one implementation.
func mergeReqBodyNoise(existing, detected map[string][]string) map[string][]string {
	return schemanoise.MergeLearned(existing, detected)
}

// buildHTTPMismatchReport finds the closest HTTP mock to the given request
// and returns a structured field-level diff report. liveBody is the live
// request body (may be nil for body-less requests); headerNoise/userBodyNoise
// are the same noise sets the matcher used, so the report never flags a field
// the matcher would have ignored. diag (from match()) tells the builder how
// far the cascade got and which candidates were still alive, so the diff is
// computed against a candidate the matcher actually considered close — not
// just the lowest-Levenshtein path. If httpMocks is nil, it fetches from
// mockDb; otherwise it uses the pre-fetched slice to avoid a redundant read.
func (h *HTTP) buildHTTPMismatchReport(ctx context.Context, request *http.Request, liveBody []byte, mockDb integrations.MockMemDb, httpMocks []*models.Mock, headerNoise, userBodyNoise map[string][]string, diag *matchDiag) *models.MockMismatchReport {
	return h.buildHTTPMismatchReportRouted(ctx, request, liveBody, mockDb, httpMocks, headerNoise, userBodyNoise, nil, true, diag)
}

// buildHTTPMismatchReportRouted is buildHTTPMismatchReport with the url noise
// and the auto-dynamic switch the call was matched under, by which the report
// says whether its closest mock is on another route (ClosestOnAnotherRoute).
func (h *HTTP) buildHTTPMismatchReportRouted(ctx context.Context, request *http.Request, liveBody []byte, mockDb integrations.MockMemDb, httpMocks []*models.Mock, headerNoise, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, diag *matchDiag) *models.MockMismatchReport {
	r, hint := h.buildHTTPMismatchReportHinted(ctx, request, liveBody, mockDb, httpMocks, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, diag)
	if hint != "" {
		r.NextSteps = strings.TrimSpace(r.NextSteps + " " + hint)
	}
	return r
}

// buildHTTPMismatchReportHinted is buildHTTPMismatchReport with the hint for
// a call shared across tests (sessionCallHint) apart, not yet in the next
// steps: "" when the recording does not state its HTTP mocks' lifetimes. A
// repeat note keeps it (markRepeat), so the hint outlives the note's own
// next step.
func (h *HTTP) buildHTTPMismatchReportHinted(ctx context.Context, request *http.Request, liveBody []byte, mockDb integrations.MockMemDb, httpMocks []*models.Mock, headerNoise, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, diag *matchDiag) (*models.MockMismatchReport, string) {
	r, places := h.buildHTTPMismatchReportOf(ctx, request, liveBody, mockDb, httpMocks, headerNoise, userBodyNoise, urlNoise, autoURLDynamic, diag)
	if r != nil && len(r.FieldDiffs) > 0 {
		var closestRef time.Time
		if r.ClosestMock != "" {
			for _, m := range httpMocks {
				if m != nil && m.Name == r.ClosestMock {
					closestRef = recordedTimestampOf(m)
					break
				}
			}
		}
		if allFieldDiffsAreClockTimeOnly(r.FieldDiffs, closestRef, integrations.AppClockNow(mockDb, time.Now())) {
			return r, ""
		}
	}
	if r != nil && request != nil {
		// The call's path tag, of its method and the path it sent, in the
		// session of ctx, the connection's: the summary may write a segment
		// a recording redacted {}, and the agent's other lines about the
		// request (utils.GetReqMeta) tag the path it sent.
		r.PathTag = models.URLPathTag(ctx, request.Method, request.URL)
	}
	if r == nil || !statesHTTPLifetimes(mockDb, httpMocks) {
		return r, ""
	}
	var closest *models.Mock
	if diag != nil {
		closest = diag.closest
	}
	return r, sessionCallHint(request, places, exactMatchingForCtx(ctx, mockDb), r, closest)
}

// viewless makes r the miss of a call whose view a test's begin or end
// replaced before keploy finished diagnosing it
// (integrations.CallViewGoneWhy): it drops all that r read of a recording,
// whichever view the read was of. That is the closest recording, its
// rendered request, the diff, the field diffs and their reasons, and the
// compared set's destination scope, and its next steps: each is advice from
// that comparison (record again, declare noise), which a call keploy could
// not compare in its own view does not take. The caller says why it has
// none (CallViewGoneWhy). The call's own summary and rendering stay
// redacted by the places r was built with.
func viewless(r *models.MockMismatchReport) {
	plain := mismatch.NewReport(r.Protocol, r.ActualSummary).
		WithDestination(r.Destination).
		WithPhase(r.MatchPhase, r.CandidateCount).Build()
	r.ClosestMock, r.ClosestMockReq, r.Diff = "", "", ""
	r.FieldDiffs, r.Differs, r.FieldReasons = nil, nil, nil
	r.DestinationScope, r.NextSteps = plain.DestinationScope, ""
	r.ClosestOnAnotherRoute = false
}

// sessionCallHint tells how to serve a call to every test, for a recording
// that serves each test its own HTTP calls only: a test that never recorded
// a call misses it though another test, or the application outside every
// test, recorded it. Without the proven switch a declared call is served to
// every test from any test's recording of it; under the switch from a
// recording made outside every test only (in TestMain or at start-up), of a
// call a keploy.yaml entry names exactly, by its method and whole path
// (models.SessionCallDeclared), and another test's recording of it stays
// that test's. Under the switch, a call an entry names is told what the
// declaration serves, and one an entry covers only by a path prefix or with
// no method the exact entry to declare. places are the report's
// (poolPlaces): a path the hint names stops before the first segment a
// recording of the pool redacted (redactedPlaces.pathPrefix).
func sessionCallHint(request *http.Request, places redactedPlaces, proven bool, report *models.MockMismatchReport, closest *models.Mock) string {
	host := request.Host
	if host == "" && request.URL != nil {
		host = request.URL.Host
	}
	// buildHTTPMismatchReportOf gave the request a URL when it had none.
	path := "/"
	if prefix := places.pathPrefix(request.URL.EscapedPath()); prefix != "" {
		path = prefix
	}
	if trimmed := changedPathPrefix(report, closest, request.Method, path); trimmed != "" && len(trimmed) < len(path) {
		path = trimmed
	}
	record := mismatch.RecordCommand()
	if !proven {
		return fmt.Sprintf("Each test is served the HTTP calls it recorded. If another test recorded this call and every test may make it (a token, a shared configuration read), declare it in keploy.yaml to serve it to every test (sessionCalls: [{host: %q, method: %q, pathPrefix: %q}]), or record again with '%s' so this test records it.",
			host, request.Method, path, record)
	}
	// The rules read the call's real path; the hint names only the part of
	// it the report may show.
	covered, named := models.SessionCallDeclared(request.Method, host, request.URL.Path)
	entry := exactSessionCall(host, request.Method, path, strings.Contains(places.decodedPath(request.URL.EscapedPath()), valueRedacted))
	switch {
	case named:
		return fmt.Sprintf("keploy.yaml declares this call a session call, which serves a recording of it made outside every test (in TestMain or at start-up) to every test; a recording another test made of it is served to that test only. Record again with '%s' so this test records it.", record)
	case covered:
		return fmt.Sprintf("A keploy.yaml sessionCalls entry covers this call only by a path prefix or with no method. A recording made outside every test (in TestMain or at start-up) is served to every test only for a call an entry names exactly, by its method and whole path, so that no recording is served to a call no one declared: to serve this one so, declare %s. A recording another test made of it is served to that test only, declared or not. Or record again with '%s' so this test records it.",
			entry, record)
	}
	return fmt.Sprintf("Each test is served the HTTP calls it recorded. If the application made this call outside every test (in TestMain or at start-up) and every test may make it (a token, a shared configuration read), declare it in keploy.yaml to serve that recording to every test (%s); a recording another test made of it is served to that test only, declared or not. Or record again with '%s' so this test records it.",
		entry, record)
}

// exactSessionCall is the keploy.yaml sessionCalls entry that names a call
// of method to host exactly, as a hint shows it: path is the call's path up
// to the first segment a recording redacted, and cut says one did, so the
// entry's pathPrefix is said to go on with the rest of the call's path,
// which the hint does not show.
func exactSessionCall(host, method, path string, cut bool) string {
	if cut {
		return fmt.Sprintf("sessionCalls: [{host: %q, method: %q, pathPrefix: the call's whole path}], a path that begins %q and goes on with segments a recording redacted, which keploy does not show", host, method, path)
	}
	return fmt.Sprintf("sessionCalls: [{host: %q, method: %q, pathPrefix: %q}]", host, method, path)
}

// segLooksDynamicOrID reports whether a URL path segment looks like a per-run
// dynamic ID or numbered object (contains a digit or is >= 16 bytes), as
// opposed to a short static route word like "rates" or "quote".
func segLooksDynamicOrID(seg string) bool {
	if len(seg) >= 16 {
		return true
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] >= '0' && seg[i] <= '9' {
			return true
		}
	}
	return false
}

// changedPathPrefix stops a sessionCalls pathPrefix before the first path
// segment that differs from the closest recording on the same route, so the
// hint never suggests a per-run dynamic ID segment.
func changedPathPrefix(report *models.MockMismatchReport, closest *models.Mock, method, livePath string) string {
	if livePath == "" || livePath == "/" {
		return livePath
	}
	if report != nil && report.Repeat != nil {
		return livePath
	}
	stopBeforeDiff := func(recPath string) string {
		if recPath == "" || recPath == livePath {
			return ""
		}
		recSegs := strings.Split(strings.TrimPrefix(recPath, "/"), "/")
		liveSegs := strings.Split(strings.TrimPrefix(livePath, "/"), "/")
		if len(recSegs) != len(liveSegs) {
			return ""
		}
		for i := range liveSegs {
			if recSegs[i] != liveSegs[i] {
				if i == 0 {
					return ""
				}
				if !segLooksDynamicOrID(recSegs[i]) && !segLooksDynamicOrID(liveSegs[i]) {
					return ""
				}
				return "/" + strings.Join(liveSegs[:i], "/") + "/"
			}
		}
		return ""
	}
	if report != nil {
		for _, fd := range report.FieldDiffs {
			if fd.Path == "path" && fd.Expected != "" {
				if p := stopBeforeDiff(fd.Expected); p != "" {
					return p
				}
			}
		}
	}
	if closest != nil && closest.Spec.HTTPReq != nil && strings.EqualFold(string(closest.Spec.HTTPReq.Method), method) {
		if rp, _ := recordedStrictURL(closest); rp != "" {
			if p := stopBeforeDiff(rp); p != "" {
				return p
			}
		}
	}
	return livePath
}

// isHTTPOutsidePollHeartbeatPath reports whether rawPath is a periodic poll,
// heartbeat, or liveness endpoint whose repeated POSTs carry changing nonces
// rather than entity lookup identifiers.
func isHTTPOutsidePollHeartbeatPath(rawPath string) bool {
	if rawPath == "" {
		return false
	}
	for _, seg := range strings.Split(strings.ToLower(rawPath), "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		switch seg {
		case "poll", "heartbeat", "ping", "health", "healthz", "ready", "readyz", "status":
			return true
		}
	}
	return false
}

func isHTTPOutsideReadOrPollPath(rawPath string) bool {
	if rawPath == "" {
		return false
	}
	for _, seg := range strings.Split(strings.ToLower(rawPath), "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		switch seg {
		case "poll", "search", "_search", "_msearch", "_count", "query",
			"find", "list", "get", "fetch", "read", "lookup", "check",
			"verify", "validate", "status", "health", "healthz", "ready",
			"readyz", "ping", "heartbeat", "token", "auth", "login", "signin", "refresh",
			"oauth", "introspect", "userinfo", "jwks", "graphql", "scroll",
			"cursor", "next":
			return true
		}
	}
	return false
}

// isNarrowOutsideHTTPWrite reports whether input is a mutating HTTP write
// outside a test (PUT/DELETE/PATCH, or a POST that is not classified as a
// read, cursor, poll, search, query, or auth/token call).
func isNarrowOutsideHTTPWrite(input *req) bool {
	if input == nil {
		return false
	}
	switch input.method {
	case http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	case http.MethodPost:
		rawURL := ""
		rawPath := ""
		if input.url != nil {
			rawURL = input.url.String()
			rawPath = input.url.Path
		}
		hdrs := make(map[string]string, len(input.header))
		for k, vs := range input.header {
			if len(vs) > 0 {
				hdrs[k] = vs[0]
			}
		}
		probe := models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method(input.method),
					URL:    rawURL,
					Header: hdrs,
					Body:   string(input.body),
				},
			},
		}
		cls := models.ClassifyOutsideCall(&probe)
		if cls == models.OutsideCallWrite {
			return true
		}
		if cls == models.OutsideCallRead || cls == models.OutsideCallCursor {
			return false
		}
		return !isHTTPOutsideReadOrPollPath(rawPath)
	default:
		return false
	}
}

// outsideMockBelongsToNoTest reports whether m belongs to no test (neither by
// ownership/mappings/pool scope nor by its recorded test window).
func outsideMockBelongsToNoTest(
	m *models.Mock,
	owner integrations.TestOwnership,
	pools integrations.PoolMembership,
	windows integrations.TestWindows,
) bool {
	if m == nil {
		return false
	}
	if owner != nil {
		if owned, known := owner.OwnedByTest(m); known && owned {
			return false
		}
	}
	if pools != nil {
		if inPool, known := pools.InPool(m); known {
			if !inPool {
				return false
			}
		}
	}
	if windows != nil {
		if at := recordedTimestampOf(m); !at.IsZero() {
			if inside, known := windows.InRecordedTestWindow(at); known {
				if inside {
					return false
				}
			}
		}
	}
	return true
}

// isOutsideWriteTenantOrUserHeader lists tenant and user identity headers that
// keep distinct tenants/users apart on an outside-of-test changed HTTP write.
func isOutsideWriteTenantOrUserHeader(lowerKey string) bool {
	switch lowerKey {
	case "x-tenant", "x-tenant-id", "tenant-id",
		"x-org-id", "x-organization-id", "x-account-id",
		"x-user-id", "x-customer-id", "x-forwarded-user", "x-remote-user":
		return true
	}
	return false
}

func isOutsideWriteCredentialHeader(lowerKey string) bool {
	switch lowerKey {
	case "authorization", "proxy-authorization", "cookie",
		"x-api-key", "api-key", "x-auth-token", "x-access-token",
		"x-amz-security-token", "x-amz-credential":
		return true
	}
	return false
}

// outsideWriteTenantHeadersMatch checks tenant and user headers on an
// outside-of-test changed HTTP write. Distinct tenants or users must never
// share an outside-of-test changed write or receipt recording.
func outsideWriteTenantHeadersMatch(
	input *req,
	m *models.Mock,
	n strictNoise,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recHdr := make(map[string]string, len(m.Spec.HTTPReq.Header))
	for k, v := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(k)
		if !isOutsideWriteTenantOrUserHeader(lk) || n.header[lk] {
			continue
		}
		recHdr[lk] = strings.TrimSpace(v)
	}
	liveHdr := make(map[string]string, len(input.header))
	for k, vs := range input.header {
		lk := strings.ToLower(k)
		if !isOutsideWriteTenantOrUserHeader(lk) || n.header[lk] {
			continue
		}
		liveHdr[lk] = strings.TrimSpace(strings.Join(vs, ","))
	}
	if len(recHdr) != len(liveHdr) {
		return false
	}
	for k, rv := range recHdr {
		lv, exists := liveHdr[k]
		if !exists || lv != rv {
			return false
		}
	}
	return true
}

func parseSigV4ScopeFromHeader(raw string) (sigv4.Scope, bool) {
	if auth, ok := sigv4.ParseAuthorization(raw); ok {
		return auth.Scope, true
	}
	return sigv4.ParseScope(raw)
}

func isAWSEphemeralSTSSigV4Pair(recRaw, liveRaw string) bool {
	rs, okR := parseSigV4ScopeFromHeader(recRaw)
	ls, okL := parseSigV4ScopeFromHeader(liveRaw)
	if !okR || !okL {
		return false
	}
	if rs.Region != ls.Region || rs.Service != ls.Service {
		return false
	}
	return strings.HasPrefix(strings.ToUpper(rs.KeyID), "ASIA") ||
		strings.HasPrefix(strings.ToUpper(ls.KeyID), "ASIA")
}

// outsideWriteLoginRank orders outside-of-test changed-write candidates by
// login/credential header identity:
//
//	0 = same credential identity (or no credential headers)
//	1 = masked, opaque, unknown, or ephemeral STS (ASIA) rotated credential
//	2 = different readable user identity (e.g. different JWT sub, Basic user,
//	    or static AWS key); callers must refuse rank >= 2.
func outsideWriteLoginRank(input *req, m *models.Mock, n strictNoise) (rank int, changedHeaders []string) {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return 1, nil
	}
	recHdr := make(map[string]string, 4)
	for k, v := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(k)
		if !isOutsideWriteCredentialHeader(lk) || n.header[lk] {
			continue
		}
		recHdr[lk] = strings.TrimSpace(v)
	}
	liveHdr := make(map[string]string, 4)
	for k, vs := range input.header {
		lk := strings.ToLower(k)
		if !isOutsideWriteCredentialHeader(lk) || n.header[lk] {
			continue
		}
		liveHdr[lk] = strings.TrimSpace(strings.Join(vs, ","))
	}
	var mockNC *util.NoiseChecker
	if len(m.Noise) > 0 {
		mockNC = util.NewNoiseChecker(m.Noise)
	}
	for k, rv := range recHdr {
		lv, ok := liveHdr[k]
		if !ok {
			if rank < 1 {
				rank = 1
			}
			changedHeaders = append(changedHeaders, k)
			continue
		}
		if lv == rv {
			continue
		}
		changedHeaders = append(changedHeaders, k)
		if authid.IsMasked(rv) || models.BothWorkloadTokens(rv, lv) {
			if rank < 1 {
				rank = 1
			}
			continue
		}
		rid, rk := authid.IdentityRecorded(rv, mockNC)
		lid, lk := authid.Identity(lv)
		if rk != authid.KindUnknown && lk != authid.KindUnknown &&
			rk != authid.KindOpaque && lk != authid.KindOpaque {
			if rk == lk && rid == lid {
				continue
			}
			// Ephemeral AWS STS (ASIA...) credentials rotate between EKS/IRSA
			// and static CI keys (AKIA...) for the same region/service without
			// representing another user.
			if rk == authid.KindSigV4 && lk == authid.KindSigV4 &&
				isAWSEphemeralSTSSigV4Pair(rv, lv) {
				if rank < 1 {
					rank = 1
				}
				continue
			}
			rank = 2
			continue
		}
		if rank < 1 {
			rank = 1
		}
	}
	for k := range liveHdr {
		if _, ok := recHdr[k]; !ok {
			if rank < 1 {
				rank = 1
			}
			changedHeaders = append(changedHeaders, k)
		}
	}
	return rank, changedHeaders
}

type outsideWriteReadableLoginGuard struct {
	loginHost               string
	liveH                   map[string]string
	liveHasOwnInCands       bool
	multiUserCands          bool
	liveHasOwnTenantInCands bool
	multiTenantCands        bool
	loginWallIdx            *models.LoginWallIndex
	oneLoginTr              *oneLoginCITracker
	isNoise                 func(string) bool
}

func (h *HTTP) newOutsideWriteReadableLoginGuard(
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	cands []*models.Mock,
	liveH map[string]string,
	loginWallIdx *models.LoginWallIndex,
	oneLoginTr *oneLoginCITracker,
) *outsideWriteReadableLoginGuard {
	loginHost := live.host
	if loginHost == "" {
		loginHost = liveHost(input)
	}
	isNoise := func(lk string) bool {
		return n.header[lk] || len(n.headerPats[lk]) > 0
	}
	if loginWallIdx == nil {
		loginWallIdx = httpLoginWallIndexFor(mockDb, cands)
	}
	if oneLoginTr == nil {
		oneLoginTr = h.oneLoginCITrackerFor(mockDb)
	}
	g := &outsideWriteReadableLoginGuard{
		loginHost:    loginHost,
		liveH:        liveH,
		loginWallIdx: loginWallIdx,
		oneLoginTr:   oneLoginTr,
		isNoise:      isNoise,
	}
	// Inspect route candidates once to detect whether the live login or tenant
	// already has a matching recording on this route, or whether multiple
	// distinct readable logins / tenants were recorded on this route.
	seenByHdr := make(map[string]map[string]struct{}, 2)
	seenTenantByHdr := make(map[string]map[string]struct{}, 2)
	for _, cm := range cands {
		if cm == nil || cm.Spec.HTTPReq == nil {
			continue
		}
		if string(cm.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if lr, _ := outsideWriteLoginRank(input, cm, n); lr == 0 {
			g.liveHasOwnInCands = true
		}
		if outsideWriteTenantHeadersMatch(input, cm, n) {
			g.liveHasOwnTenantInCands = true
		}
		var mockNC *util.NoiseChecker
		if len(cm.Noise) > 0 {
			mockNC = util.NewNoiseChecker(cm.Noise)
		}
		for hk, rv := range cm.Spec.HTTPReq.Header {
			lk := strings.ToLower(hk)
			if isNoise(lk) {
				continue
			}
			rv = strings.TrimSpace(rv)
			if rv == "" || authid.IsMasked(rv) {
				continue
			}
			if isOutsideWriteTenantOrUserHeader(lk) {
				norm := models.NormalizeLoginWallValue(lk, rv)
				if norm == "" {
					norm = rv
				}
				if seenTenantByHdr[lk] == nil {
					seenTenantByHdr[lk] = make(map[string]struct{}, 2)
				}
				seenTenantByHdr[lk][norm] = struct{}{}
				if len(seenTenantByHdr[lk]) >= 2 {
					g.multiTenantCands = true
				}
			}
			if !isOutsideWriteCredentialHeader(lk) {
				continue
			}
			ident := ""
			if rid, rk := authid.IdentityRecorded(rv, mockNC); rk != authid.KindUnknown && rk != authid.KindOpaque && rid != "" {
				ident = string(rk) + ":" + rid
			} else if ru := models.ReadableLoginUser(lk, rv); ru != "" {
				ident = ru
			}
			if ident == "" {
				continue
			}
			if seenByHdr[lk] == nil {
				seenByHdr[lk] = make(map[string]struct{}, 2)
			}
			seenByHdr[lk][ident] = struct{}{}
			if len(seenByHdr[lk]) >= 2 {
				g.multiUserCands = true
			}
		}
	}
	return g
}

// blocksDiffReadable reports whether an outside-of-test changed write whose
// readable login differs from candidate m (outsideWriteLoginRank >= 2) must be
// refused. An unseen CI login (or a login recorded only on a different route)
// on a single-login route is permitted until the recorded login is seen live;
// any login with a recording of its own on this route, any multi-user route,
// or any call after the recorded login was already seen live stays refused.
func (g *outsideWriteReadableLoginGuard) blocksDiffReadable(m *models.Mock) bool {
	if g == nil || m == nil || m.Spec.HTTPReq == nil {
		return true
	}
	if g.liveHasOwnInCands || g.multiUserCands {
		return true
	}
	if g.oneLoginTr != nil && g.oneLoginTr.hasSeenRecordedLoginLive(g.loginHost, g.liveH, m, g.loginWallIdx, g.isNoise) {
		return true
	}
	return false
}

// blocksDiffTenant reports whether an outside-of-test changed write whose
// tenant/org/account header differs from candidate m must be refused. A single
// renamed CI tenant header on a single-tenant route is permitted while the
// recorded tenant has never been seen live and the live tenant has no
// recording of its own on this route; missing/extra tenant keys, multi-tenant
// routes, and any call after the recorded tenant was seen live stay refused.
func (g *outsideWriteReadableLoginGuard) blocksDiffTenant(input *req, m *models.Mock, n strictNoise) bool {
	if outsideWriteTenantHeadersMatch(input, m, n) {
		return false
	}
	if g == nil || input == nil || m == nil || m.Spec.HTTPReq == nil {
		return true
	}
	if g.liveHasOwnTenantInCands || g.multiTenantCands {
		return true
	}
	recKeys := make(map[string]struct{}, 2)
	for hk := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !isOutsideWriteTenantOrUserHeader(lk) || g.isNoise(lk) {
			continue
		}
		recKeys[lk] = struct{}{}
	}
	liveKeys := make(map[string]struct{}, 2)
	for lk := range g.liveH {
		if !isOutsideWriteTenantOrUserHeader(lk) || g.isNoise(lk) {
			continue
		}
		liveKeys[lk] = struct{}{}
	}
	if len(recKeys) == 0 || len(recKeys) != len(liveKeys) {
		return true
	}
	for lk := range recKeys {
		if _, ok := liveKeys[lk]; !ok {
			return true
		}
	}
	if g.oneLoginTr != nil && g.oneLoginTr.hasSeenRecordedLoginLive(g.loginHost, g.liveH, m, g.loginWallIdx, g.isNoise) {
		return true
	}
	return false
}

func destHostnameOnly(d destination) string {
	h := strings.ToLower(strings.TrimSpace(d.host))
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(h, "[]")
}

func sameOutsideHostPort(a, b destination) bool {
	if sameDestination(a, b) {
		return true
	}
	ah := strings.ToLower(strings.TrimSpace(a.host))
	bh := strings.ToLower(strings.TrimSpace(b.host))
	return ah != "" && bh != "" && ah == bh
}

func recordedSetHasDestination(mockDb integrations.MockMemDb, cands []*models.Mock, target destination) bool {
	return recordedSetHasDestinationCtx(context.Background(), mockDb, cands, target)
}

func recordedSetHasDestinationCtx(ctx context.Context, mockDb integrations.MockMemDb, cands []*models.Mock, target destination) bool {
	if strings.TrimSpace(target.host) == "" {
		return false
	}
	for _, m := range cands {
		if m != nil && sameOutsideHostPort(target, recordedDestination(m)) {
			return true
		}
	}
	if mockDb == nil {
		return false
	}
	if !target.container {
		if has, authoritative := httpGlobalPoolHasHost(mockDb, target); authoritative {
			return has
		}
	} else if has, authoritative := httpGlobalPoolHasHost(mockDb, target); authoritative && has {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	found := false
	okAll, errAll := integrations.RangeAllRecordedSet(mockDb, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		m, err := load()
		if err != nil || m == nil || m.Kind != models.HTTP {
			return true
		}
		if sameOutsideHostPort(target, recordedDestination(m)) {
			found = true
			return false
		}
		return true
	})
	if errAll == nil && okAll {
		return found
	}
	if ctx != nil && ctx.Err() != nil {
		return found
	}
	_, _ = integrations.RangeRecordedSet(mockDb, models.HTTP, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		m, err := load()
		if err != nil || m == nil {
			return true
		}
		if sameOutsideHostPort(target, recordedDestination(m)) {
			found = true
			return false
		}
		return true
	})
	if found {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if sess, err := mockDb.GetSessionMocks(); err == nil {
		for _, m := range sess {
			if m != nil && m.Kind == models.HTTP && sameOutsideHostPort(target, recordedDestination(m)) {
				return true
			}
		}
	}
	return false
}

// outsideWriteHostTier checks destination compatibility for outside-of-test
// changed writes while remaining port-tolerant for ephemeral/testcontainer
// ports on the same hostname:
//
//	 0 = exact same destination (host:port)
//	 1 = same hostname, different port (ephemeral/container port)
//	 2 = different hostname where live host:port occurs nowhere in recording (CI host rename)
//	-1 = different hostname where live host:port exists elsewhere in recording (refused)
func outsideWriteHostTier(live destination, m *models.Mock, liveHostKnownInSet bool) int {
	recDest := recordedDestination(m)
	if sameDestination(live, recDest) {
		return 0
	}
	lh := destHostnameOnly(live)
	rh := destHostnameOnly(recDest)
	if lh == "" || rh == "" || lh == rh {
		return 1
	}
	if liveHostKnownInSet {
		return -1
	}
	return 2
}

// filterOutsideChangedWriteCandidates enforces the outside-of-test changed-write
// rule: a changed HTTP write outside every open test may only be answered by an
// UNUSED recording that belongs to NO test (neither by mappings/pool scope nor
// by its recorded test window); candidates are ordered by host match (same
// host:port -> same hostname ignoring port -> CI-renamed host), login identity
// (same -> unknown/masked/ephemeral STS; distinct readable users refused),
// fewest differing values, and earliest unused recording in recorded order on
// ties with one notice per call shape.
func (h *HTTP) filterOutsideChangedWriteCandidates(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	cands []*models.Mock,
) []*models.Mock {
	if len(cands) == 0 {
		return nil
	}
	// Row 118: if an exact byte-equal recording exists anywhere in the full
	// recorded set while none of the current changed-write candidates is
	// byte-equal, refuse to serve an unrelated outside recording.
	if len(h.byteEqualBodyMatches(input.body, cands)) == 0 || len(input.body) == 0 {
		if exactInSet, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live); exactInSet {
			hasExactInCands := false
			livePath := normalizeExactPath(input.url.Path)
			liveQuery := input.url.Query()
			for _, m := range cands {
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if mp, okP := recordedURLPath(m.Spec.HTTPReq.URL); okP && normalizeExactPath(mp) == livePath &&
					bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body) &&
					recordedQueryEqual(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams, liveQuery) {
					hasExactInCands = true
					break
				}
			}
			if !hasExactInCands {
				return nil
			}
		}
	}
	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	servedTracker := servedInReplayFor(mockDb)
	liveHostKnown := recordedSetHasDestinationCtx(ctx, mockDb, cands, live)
	liveH := buildLiveHeaderLower(input.header)
	liveLoginKnownInCands := anyFitHasExactLogin(cands, liveH)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	namelessPersonPref := livePerson == "" && h.namelessPersonPreferred(input, cands)
	livePersonKnownInCands := false
	var readableLoginGuard *outsideWriteReadableLoginGuard
	ensureLoginGuard := func() *outsideWriteReadableLoginGuard {
		if readableLoginGuard == nil {
			readableLoginGuard = h.newOutsideWriteReadableLoginGuard(input, live, mockDb, n, cands, liveH, nil, nil)
		}
		return readableLoginGuard
	}
	var structEligible []*models.Mock
	for _, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
			continue
		}
		if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
			continue
		}
		if !outsideWriteTenantHeadersMatch(input, m, n) && ensureLoginGuard().blocksDiffTenant(input, m, n) {
			continue
		}
		structEligible = append(structEligible, m)
		if livePerson != "" && h.cachedMockPerson(m) == livePerson {
			livePersonKnownInCands = true
		}
	}
	if len(structEligible) > 0 && h.isMaskedBodySignInIndistinguishable(input, structEligible) {
		// When an obfuscated recording masks every candidate's body sign-in
		// token so the recording cannot distinguish who is who, compare
		// non-token fields via strictDiff first so distinct request kinds
		// never collapse onto an earlier unrelated recording; break equal-diff
		// ties by host compatibility and earliest recorded order.
		type maskedRank struct {
			mock      *models.Mock
			hostTier  int
			diffCount int
		}
		ranked := make([]maskedRank, 0, len(structEligible))
		for _, m := range structEligible {
			ranked = append(ranked, maskedRank{
				mock:      m,
				hostTier:  outsideWriteHostTier(live, m, liveHostKnown),
				diffCount: len(strictDiff(ctx, input, live, m, n)),
			})
		}
		sort.SliceStable(ranked, func(i, j int) bool {
			if ranked[i].hostTier != ranked[j].hostTier {
				return ranked[i].hostTier < ranked[j].hostTier
			}
			if ranked[i].diffCount != ranked[j].diffCount {
				return ranked[i].diffCount < ranked[j].diffCount
			}
			return recordedBefore(ranked[i].mock, ranked[j].mock)
		})
		return []*models.Mock{ranked[0].mock}
	}

	type candRank struct {
		mock         *models.Mock
		hostTier     int
		loginRank    int
		personRank   int
		workloadRank int
		diffCount    int
		noticeFields []string
	}
	eligible := make([]candRank, 0, len(cands))
	minUsedDiffs := -1
	for _, m := range cands {
		if m == nil {
			continue
		}
		alreadyUsed := integrations.OutsideUsedBetween(mockDb, m.Name) ||
			(servedTracker != nil && servedTracker.wasServedInReplay(m.Name))
		if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
			continue
		}
		ht := outsideWriteHostTier(live, m, liveHostKnown)
		if ht < 0 {
			continue
		}
		if !outsideWriteTenantHeadersMatch(input, m, n) && ensureLoginGuard().blocksDiffTenant(input, m, n) {
			continue
		}
		lr, changedLogins := outsideWriteLoginRank(input, m, n)
		if lr >= 2 {
			if ensureLoginGuard().blocksDiffReadable(m) {
				continue
			}
		}
		if liveLoginKnownInCands && lr > 0 && !anyFitHasExactLogin([]*models.Mock{m}, liveH) && !outsideWriteCredentialMasked(m, n) {
			continue
		}
		pr := 0
		if m.Spec.HTTPReq != nil {
			cp := h.cachedMockPerson(m)
			if livePerson != "" {
				if livePersonKnownInCands && cp != "" && cp != livePerson {
					continue
				}
				if cp != livePerson {
					pr = 1
				}
			} else if namelessPersonPref && cp != "" {
				pr = 1
			}
		}
		enforceSingle := !mockMatchesExactPathAndQuery(input, m)
		if alreadyUsed || (!isNarrowOutsideHTTPWrite(input) && !isHTTPShapeDataFreeFromAnswers(input, cands)) {
			if !h.allowOutsideChangedValueForMock(ctx, mockDb, input, live, m, n, servedTracker, enforceSingle) {
				continue
			}
		}
		candDiffs := strictDiff(ctx, input, live, m, n)
		envBlocked := false
		for _, d := range candDiffs {
			if isOutsideWriteEnvOrServiceBodyKey(d.diff.Path) && outsideEnvOrServiceDiffBlocked(mockDb, m, cands, d) {
				envBlocked = true
				break
			}
		}
		if envBlocked {
			continue
		}
		diffs := len(candDiffs)
		if alreadyUsed {
			if minUsedDiffs < 0 || diffs < minUsedDiffs {
				minUsedDiffs = diffs
			}
			continue
		}
		var notices []string
		if ht == 2 {
			notices = append(notices, "host")
		}
		if lr > 0 || len(changedLogins) > 0 {
			notices = append(notices, changedLogins...)
		}
		eligible = append(eligible, candRank{
			mock:         m,
			hostTier:     ht,
			loginRank:    lr,
			personRank:   pr,
			workloadRank: outsideWorkloadBodyClaimDiffs(input, m),
			diffCount:    diffs,
			noticeFields: notices,
		})
	}
	if len(eligible) == 0 {
		return nil
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].hostTier != eligible[j].hostTier {
			return eligible[i].hostTier < eligible[j].hostTier
		}
		if eligible[i].personRank != eligible[j].personRank {
			return eligible[i].personRank < eligible[j].personRank
		}
		if eligible[i].workloadRank != eligible[j].workloadRank {
			return eligible[i].workloadRank < eligible[j].workloadRank
		}
		if eligible[i].loginRank != eligible[j].loginRank {
			return eligible[i].loginRank < eligible[j].loginRank
		}
		if eligible[i].diffCount != eligible[j].diffCount {
			return eligible[i].diffCount < eligible[j].diffCount
		}
		return recordedBefore(eligible[i].mock, eligible[j].mock)
	})
	bestPR, bestWR := eligible[0].personRank, eligible[0].workloadRank
	bestHT, bestLR, bestDiffs := eligible[0].hostTier, eligible[0].loginRank, eligible[0].diffCount
	var best []candRank
	for _, e := range eligible {
		if e.personRank == bestPR && e.workloadRank == bestWR && e.hostTier == bestHT && e.loginRank == bestLR && e.diffCount == bestDiffs {
			best = append(best, e)
		}
	}
	if !n.noiseStrict && len(best) > 1 && len(input.body) > 0 {
		bestMocks := make([]*models.Mock, len(best))
		for i, e := range best {
			bestMocks[i] = e.mock
		}
		narrowed := narrowFitsByWordSkeleton(ctx, mockDb, input, live, n, bestMocks, nil, nil)
		if len(narrowed) > 0 && len(narrowed) < len(best) {
			keep := make(map[*models.Mock]bool, len(narrowed))
			for _, nm := range narrowed {
				keep[nm] = true
			}
			filtered := make([]candRank, 0, len(narrowed))
			for _, e := range best {
				if keep[e.mock] {
					filtered = append(filtered, e)
				}
			}
			if len(filtered) > 0 {
				best = filtered
			}
		}
	}
	picked := best[0]
	// If a used wall-passing recording fits strictly closer than every unused
	// recording, or the unused pick fails released JSON body-key matching,
	// return nil so the caller falls through to selectOutsideRuleASecondLook
	// over all candidates (avoiding cross-operation answers or 502s).
	if minUsedDiffs >= 0 && minUsedDiffs < picked.diffCount {
		return nil
	}
	if len(input.body) > 0 && pkg.IsJSON(input.body) {
		if bm, bErr := h.PerformBodyMatch(ctx, []*models.Mock{picked.mock}, input.body); bErr != nil || len(bm) == 0 {
			return nil
		}
	}
	if pairsTracker := h.headerPreferencePairsFor(mockDb); pairsTracker != nil && h.Logger != nil {
		if len(best) > 1 {
			shapeKey := "outside_write_tie:" + noticeRouteKey(input, picked.mock)
			if pairsTracker.EmitNoticeOnce(shapeKey) {
				h.Logger.Info("HTTP replay notice: tied outside-of-test changed write answered with earliest unused unowned recording (reported once per call shape; values omitted)",
					zap.String("route", noticeRouteKey(input, picked.mock)),
					zap.Int("tiedUnused", len(best)))
			}
		}
		if len(picked.noticeFields) > 0 {
			sort.Strings(picked.noticeFields)
			uniq := slices.Compact(picked.noticeFields)
			shapeKey := "outside_write_hdr:" + noticeRouteKey(input, picked.mock) + ":" + strings.Join(uniq, ",")
			if pairsTracker.EmitNoticeOnce(shapeKey) {
				h.Logger.Info("HTTP replay notice: outside-of-test changed write answered with changed login or host header (reported once per call shape; values omitted)",
					zap.String("route", noticeRouteKey(input, picked.mock)),
					zap.Strings("headers", uniq))
			}
		}
	}
	return []*models.Mock{picked.mock}
}

// isHTTPOutsideReceiptIgnoredHeader is the closed list of HTTP response
// headers ignored when checking whether multiple outside-of-test write
// recordings returned identical answers (Date and request/trace id headers).
func isHTTPOutsideReceiptIgnoredHeader(lowerKey string) bool {
	switch lowerKey {
	case "date", "request-id", "x-request-id", "x-trace-id",
		"traceparent", "tracestate", "x-correlation-id",
		"x-amzn-requestid", "x-amz-request-id", "x-amz-id-2",
		"x-b3-traceid", "x-b3-spanid",
		"x-response-time", "server-timing", "x-runtime", "age", "etag",
		"x-envoy-upstream-service-time", "x-served-by", "x-cache", "x-cache-hits",
		"x-timer", "cf-ray", "via", "x-varnish",
		"x-kong-upstream-latency", "x-kong-proxy-latency", "x-cloud-trace-context":
		return true
	}
	return false
}

func httpOutsideResponsesEqualIgnoringReceiptHeaders(a, b *models.HTTPResp) bool {
	if a == nil || b == nil {
		return false
	}
	if a.StatusCode != b.StatusCode {
		return false
	}
	if a.EffectiveBody() != b.EffectiveBody() {
		return false
	}
	norm := func(hdr map[string]string) map[string]string {
		out := make(map[string]string, len(hdr))
		for k, v := range hdr {
			lk := strings.ToLower(k)
			if isHTTPOutsideReceiptIgnoredHeader(lk) {
				continue
			}
			out[lk] = strings.TrimSpace(v)
		}
		return out
	}
	na, nb := norm(a.Header), norm(b.Header)
	if len(na) != len(nb) {
		return false
	}
	for k, va := range na {
		if nb[k] != va {
			return false
		}
	}
	return true
}

func isHTTPPureReceiptResponse(resp *models.HTTPResp) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	body := strings.TrimSpace(resp.EffectiveBody())
	switch body {
	case "", "{}", "true", "ok", "OK", "pong", "PONG",
		`{"ok":true}`, `{"ok": true}`, `{"status":"ok"}`, `{"status": "ok"}`,
		`{"status":"UP"}`, `{"status": "UP"}`, `{"status":"up"}`, `{"status": "up"}`,
		`{"code":0}`, `{"code": 0}`, `{"partialSuccess":{}}`, `{"partialSuccess": {}}`,
		`{"success":true}`, `{"success": true}`, `{"accepted":true}`, `{"accepted": true}`:
		return true
	}
	return false
}

func collectJSONScalarLeafStrings(v any, out map[string]struct{}) {
	switch x := v.(type) {
	case map[string]any:
		for _, child := range x {
			collectJSONScalarLeafStrings(child, out)
		}
	case []any:
		for _, child := range x {
			collectJSONScalarLeafStrings(child, out)
		}
	case string:
		if s := strings.TrimSpace(x); s != "" {
			out[s] = struct{}{}
		}
	case json.Number:
		if s := strings.TrimSpace(x.String()); s != "" {
			out[s] = struct{}{}
		}
	case float64:
		out[strconv.FormatFloat(x, 'f', -1, 64)] = struct{}{}
	}
}

func responseEchoesUnmatchedRequestDiff(resp *models.HTTPResp, diffs []strictField) bool {
	if resp == nil || len(diffs) == 0 {
		return false
	}
	body := strings.TrimSpace(resp.EffectiveBody())
	if body == "" || body == "{}" {
		return false
	}
	leaves := make(map[string]struct{}, 8)
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err == nil {
		collectJSONScalarLeafStrings(parsed, leaves)
	}
	if len(leaves) == 0 {
		leaves[body] = struct{}{}
	}
	for _, d := range diffs {
		rec := strings.TrimSpace(d.diff.Expected)
		act := strings.TrimSpace(d.diff.Actual)
		if unq, err := strconv.Unquote(rec); err == nil {
			rec = strings.TrimSpace(unq)
		}
		if unq, err := strconv.Unquote(act); err == nil {
			act = strings.TrimSpace(unq)
		}
		if rec == "" || rec == act {
			continue
		}
		if _, found := leaves[rec]; found {
			return true
		}
	}
	return false
}

// isOutsideWriteProtectedBodyKey reports whether any segment of a body.*
// diff path names an identity, tenant, routing, or operation field that must
// never differ on a used-receipt outside-of-test write fallback.
func isOutsideWriteEntityQueryKey(diffPath string) bool {
	trimmed := strings.TrimPrefix(strings.ToLower(diffPath), "query.")
	for _, part := range strings.Split(trimmed, ".") {
		part = strings.TrimSpace(part)
		switch part {
		case "tenant", "tenant_id", "tenantid",
			"org", "org_id", "orgid", "organization", "organization_id",
			"account", "account_id", "accountid",
			"user", "user_id", "userid", "username", "owner",
			"customer", "customer_id", "customerid",
			"role", "scope":
			return true
		}
	}
	return false
}

// tryFastExactOutsideBucket walks a large (>16) immutable resident outside-pool
// bucket in O(1) amortized time using integrations.WalkExactKey + ExactKeyCursor,
// skipping already-used entries and stopping on the first exact unused hit (or,
// when all recordings in the bucket are used on a repeatable read, repeating the
// newest-used recording without copying or sorting the whole bucket). Any
// non-trivial candidate (noise, clocks, variables, login headers, cross-host,
// absent-header rules, or ambiguous person identity) bails out cleanly to the
// full orderOutsideBucket + laxPasses path so fast == full holds identically.
func (h *HTTP) tryFastExactOutsideBucket(
	matchCtx context.Context,
	how *servedAs,
	input *req,
	mockDb integrations.MockMemDb,
	otSnap *outsidePoolEntry,
	rawBucket []*models.Mock,
	method, path string,
	headerNoise map[string][]string,
	statefulMocks bool,
) (matched bool, served *models.Mock, retry bool, err error) {
	if input == nil || input.url == nil || otSnap == nil || len(rawBucket) <= 16 {
		return false, nil, false, nil
	}
	liveH := buildLiveHeaderLower(input.header)
	if models.RequestPersonIdentity(liveH, string(input.body)) != "" {
		return false, nil, false, nil
	}
	if liveHasOutsideLoginHeader(input.header) || liveHasHTTPSelectorHeader(input.header, headerNoise) {
		return false, nil, false, nil
	}
	bucketKey := method + "\x00" + path
	if !otSnap.hasUniformConsumeMode(bucketKey, rawBucket) {
		return false, nil, false, nil
	}
	if len(headerNoise) > 0 && !otSnap.hasUniformRankingHeaders(bucketKey, rawBucket) {
		return false, nil, false, nil
	}
	liveDest := liveDestination(matchCtx, input)
	reqQuery := input.url.Query()
	isReadOnly := isReadOnlyOrLookupHTTPInput(input)
	if isReadOnly && !integrations.MockReplaySession(mockDb) && !isHTTPBeforeFirstTest(mockDb) {
		if curP, schedP, hasP := integrations.CurrentPauseIndex(mockDb); hasP && schedP != nil && curP > 0 {
			if rp0, placed0 := integrations.RecordingPauseIndex(schedP, rawBucket[0]); placed0 && rp0 != curP {
				return false, nil, false, nil
			}
		}
	}
	sg, hasSG := mockDb.(integrations.StagingGenerations)
	sr, hasSR := mockDb.(integrations.SpentReader)
	servedTracker := servedInReplayFor(mockDb)
	tr := h.oneLoginCITrackerFor(mockDb)
	cur := otSnap.exactCursorForBucket(method, path)
	seqView, hasSV := integrations.SequenceViewOf(mockDb)
	if hasSV && (seqView.Test != "" || seqView.WorkerBand) {
		return false, nil, false, nil
	}
	bgCursor, hasBG := integrations.BackgroundCursorOf(mockDb)
	own, _ := matchCtx.Value(ownedKey{}).(func(*models.Mock) bool)
	// cursorForMock returns the exact MockCursor that bandWalkStaged /
	// servedWalk uses for a ConsumeCursorSaturate outside recording so fast
	// serves read and advance the identical store cursor marks as the full path.
	cursorForMock := func(m *models.Mock) integrations.MockCursor {
		if !statefulMocks || m == nil || m.TestModeInfo.Consume != models.ConsumeCursorSaturate || !hasSV {
			return nil
		}
		if hasBG && bgCursor != nil && own != nil && !own(m) {
			return bgCursor
		}
		if seqView.Worker != nil && seqView.Worker(m) {
			return seqView.Between
		}
		return seqView.Cursor
	}

	isDeleteSpent := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		if hasSG && m.Name != "" && sg.MockSpent(m.Name) {
			return true
		}
		if hasSR && sr.Spent(m) {
			return true
		}
		return false
	}
	isUsed := func(m *models.Mock) bool {
		if isDeleteSpent(m) {
			return true
		}
		if m.Name == "" {
			return false
		}
		if mc := cursorForMock(m); mc != nil {
			if mc.MockCursorIndex(servedKey(m), 2) > 0 {
				return true
			}
		}
		if otSnap.wasKeptServed(m.Name) {
			return true
		}
		if tr != nil && tr.wasRuleAServed(m.Name) {
			return true
		}
		if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
			return true
		}
		if integrations.OutsideUsedBetween(mockDb, m.Name) {
			return true
		}
		return false
	}

	// checkExact returns (exact, bailOut): bailOut=true means this candidate
	// needs full laxPasses (noise, login, variables, cross-host, stateful write).
	checkExact := func(m *models.Mock) (exact bool, bailOut bool) {
		if m == nil || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) {
			return false, false
		}
		if httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Clocks) > 0 ||
			hasVariables(m) || mockHasOutsideLoginHeader(m) || mockHasRedactedURLSlot(m) ||
			integrations.AbsentVerdictFor(mockDb, m) != nil ||
			integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) {
			return false, true
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			if !isReadOnly {
				return false, true
			}
			// Without SequenceView under ExactServing, fall back to full
			// cursorPickForOutside so cursor marks never drift.
			if !hasSV && integrations.ExactServing(mockDb) {
				return false, true
			}
		}
		if liveDest.host != "" && !sameDestination(liveDest, recordedDestination(m)) {
			return false, true
		}
		recBody := m.Spec.HTTPReq.EffectiveBody()
		if len(recBody) != len(input.body) || recBody != string(input.body) {
			return false, false
		}
		if !h.queryParamsMatchWithNoiseOpts(matchCtx, m.Spec.HTTPReq.URLParams, reqQuery, nil, nil, nil, false, false, dynamicval.Options{}, nil) {
			return false, false
		}
		if okH, _ := h.headersContainKeysWithAbsentCtx(matchCtx, m.Spec.HTTPReq.Header, input.header, headerNoise, m.Spec.Metadata, nil, nil, models.RequestHeaderAbsentNoise{}, liveDest.host); !okH {
			return false, false
		}
		return true, false
	}

	for attempt := 0; attempt < 8; attempt++ {
		var (
			picked     *models.Mock
			pickedIdx  = -1
			aborted    bool
			nonMatches int
		)
		integrations.WalkExactKey(cur, rawBucket, isUsed, integrations.UsedNone, false, func(m *models.Mock, idx int, unused bool, allUnusedExhausted bool) integrations.ExactWalkAction {
			if unused && otSnap.isExactIdxInFlight(bucketKey, idx) {
				return integrations.WalkContinue
			}
			okExact, bail := checkExact(m)
			if bail {
				aborted = true
				return integrations.WalkStop
			}
			if !okExact {
				nonMatches++
				if nonMatches > 32 {
					aborted = true
					return integrations.WalkStop
				}
				return integrations.WalkContinue
			}
			if integrations.CanStopExactWalk(integrations.ExactWalkStopInput{
				ExactMatch:          true,
				Unused:              unused,
				AllUnusedExhausted:  allUnusedExhausted,
				BestScope:           true,
				RecordedOrder:       true,
				LoginSatisfied:      true,
				ConnectionSatisfied: true,
				WholeWalkRequired:   httpCompareBypassFastPaths.Load(),
			}) {
				if unused {
					if !otSnap.tryReserveExactIdx(bucketKey, idx) {
						return integrations.WalkContinue
					}
					if isUsed(m) {
						otSnap.releaseExactIdx(bucketKey, idx)
						return integrations.WalkContinue
					}
				}
				picked = m
				pickedIdx = idx
				return integrations.WalkStop
			}
			return integrations.WalkMatchKeep
		})
		if aborted {
			return false, nil, false, nil
		}
		fromUnusedPhase := picked != nil

		// Phase 2 (all recordings in bucket used): for repeatable outside reads,
		// repeat the newest-used / newest-recorded exact match in O(1) without ever
		// hiding ConsumeCursorSaturate or LifetimeSession recordings.
		if picked == nil && nonMatches == 0 && isReadOnly {
			cand := otSnap.lastKeptForBucket(method, path)
			if cand == nil || isDeleteSpent(cand) {
				for i := len(rawBucket) - 1; i >= 0; i-- {
					if !isDeleteSpent(rawBucket[i]) {
						cand = rawBucket[i]
						break
					}
				}
			}
			if cand != nil {
				okExact, bail := checkExact(cand)
				if bail || !okExact {
					return false, nil, false, nil
				}
				if integrations.CanStopExactWalk(integrations.ExactWalkStopInput{
					ExactMatch:          true,
					Unused:              false,
					AllUnusedExhausted:  true,
					BestScope:           true,
					RecordedOrder:       true,
					LoginSatisfied:      true,
					ConnectionSatisfied: true,
					WholeWalkRequired:   httpCompareBypassFastPaths.Load(),
				}) {
					picked = cand
				}
			}
		}
		if picked == nil {
			return false, nil, false, nil
		}

		sv, claimed, cErr := h.claim(context.WithValue(matchCtx, keepForRepeatsKey{}, true), picked, mockDb, nil, nil)
		if cErr != nil {
			if fromUnusedPhase && pickedIdx >= 0 {
				cur.RewindTo(pickedIdx)
				otSnap.releaseExactIdx(bucketKey, pickedIdx)
			}
			return false, nil, false, cErr
		}
		if !claimed {
			if fromUnusedPhase && pickedIdx >= 0 {
				cur.RewindTo(pickedIdx)
				otSnap.releaseExactIdx(bucketKey, pickedIdx)
				continue
			}
			return false, nil, true, nil
		}
		if sv != nil {
			nonConsuming := how != nil && how.nonConsumingRuleA
			if !nonConsuming {
				recordServedAbsentExcusedForHTTP(matchCtx, mockDb, picked, input, headerNoise, false)
				if isReadOnly && servedTracker != nil && picked.Name != "" {
					servedTracker.recordServedWithDateSig(picked.Name, liveReadDateSignature(input))
					servedTracker.recordServedOwnExact(picked.Name)
				}
				if mc := cursorForMock(picked); mc != nil {
					key := servedKey(picked)
					if mc.MockCursorIndex(key, 2) == 0 {
						mc.AdvanceMockCursor(key, 0, 2)
					}
				}
				if isReadOnly && tr != nil && picked.Name != "" {
					tr.markRuleAServed(picked.Name)
				}
				otSnap.noteKeepingServe(mockDb, picked)
				if fromUnusedPhase && pickedIdx >= 0 {
					cur.MarkUsedAt(pickedIdx)
				}
			}
			noteServedAs(how, false, false)
			h.noteOutsideTestServe(matchCtx, input, mockDb, sv, headerNoise, nil, nil, nonConsuming)
		}
		if fromUnusedPhase && pickedIdx >= 0 {
			otSnap.releaseExactIdx(bucketKey, pickedIdx)
		}
		return true, sv, false, nil
	}
	return false, nil, false, nil
}

// isOutsideWriteTenantBodyKey reports whether any segment of a body.* diff
// path is a multi-tenant isolation key (tenant/org/workspace) that must never
// cross-serve even on data-free/empty-object write receipts.
func isOutsideWriteTenantBodyKey(diffPath string) bool {
	low := strings.ToLower(strings.TrimSpace(diffPath))
	if !strings.HasPrefix(low, "body.") {
		return false
	}
	trimmed := strings.TrimPrefix(low, "body.")
	for _, part := range strings.Split(trimmed, ".") {
		if br := strings.IndexByte(part, '['); br >= 0 {
			part = part[:br]
		}
		switch strings.TrimSpace(part) {
		case "tenant", "tenant_id", "tenantid", "org", "org_id", "orgid",
			"organization", "organization_id", "organizationid",
			"workspace", "workspace_id", "workspaceid":
			return true
		}
	}
	return false
}

// isOutsideWriteExplicitIdentityBodyKey reports whether any segment of a body.*
// diff path is an explicit whole-name tenant/org/account/user/customer/role/scope
// field (without substring matching such as idempotency_key, dedup_key, or key).
func isOutsideWriteExplicitIdentityBodyKey(diffPath string) bool {
	low := strings.ToLower(strings.TrimSpace(diffPath))
	if !strings.HasPrefix(low, "body.") {
		return false
	}
	trimmed := strings.TrimPrefix(low, "body.")
	for _, part := range strings.Split(trimmed, ".") {
		if br := strings.IndexByte(part, '['); br >= 0 {
			part = part[:br]
		}
		part = strings.TrimSpace(part)
		switch part {
		case "tenant", "tenant_id", "tenantid",
			"org", "org_id", "orgid", "organization", "organization_id",
			"account", "account_id", "accountid",
			"user", "user_id", "userid", "username", "owner",
			"customer", "customer_id", "customerid",
			"role", "scope":
			return true
		}
	}
	return false
}

func isOutsideWriteRoutingBodyKey(diffPath string) bool {
	low := strings.ToLower(strings.TrimSpace(diffPath))
	if !strings.HasPrefix(low, "body.") {
		return false
	}
	trimmed := strings.TrimPrefix(low, "body.")
	for _, part := range strings.Split(trimmed, ".") {
		if br := strings.IndexByte(part, '['); br >= 0 {
			part = part[:br]
		}
		switch strings.TrimSpace(part) {
		case "table", "topic", "queue", "operation", "action", "kind":
			return true
		}
	}
	return false
}

// outsideIdentityBodyDiffBlocked asks dynamicval before refusing an explicit
// identity body key on an outside-of-test write, blocking only when dynamicval
// judges the pair VerdictDifferent (never blocking app-made UUIDs/tokens or
// Unclear values).
func outsideIdentityBodyDiffBlocked(mockDb integrations.MockMemDb, m *models.Mock, d strictField) bool {
	if !isOutsideWriteExplicitIdentityBodyKey(d.diff.Path) {
		return false
	}
	recVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Expected))
	liveVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Actual))
	if recVal == "" || liveVal == "" {
		return true
	}
	opts := dynamicval.Options{
		FieldName:  d.diff.Path,
		RecordedAt: recordedTimestampOf(m),
		Now:        integrations.AppClockNow(mockDb, time.Now()),
	}
	v, _, _ := dynamicval.MatchFieldValueVerdict(d.diff.Path, recVal, liveVal, opts)
	return v == dynamicval.VerdictDifferent
}

// outsideProtectedBodyDiffBlocked reports whether a body.* diff should block
// outside-of-test receipt fallback or second look: blocks routing/operation
// keys verbatim and explicit identity keys only when dynamicval judges them
// VerdictDifferent (never blocking idempotency_key, dedup_key, key, or
// app-made UUIDs in user_id/userId).
func outsideProtectedBodyDiffBlocked(mockDb integrations.MockMemDb, m *models.Mock, d strictField) bool {
	if isOutsideWriteRoutingBodyKey(d.diff.Path) {
		return true
	}
	return outsideIdentityBodyDiffBlocked(mockDb, m, d)
}

func isOutsideWriteProtectedBodyKey(diffPath string) bool {
	trimmed := strings.TrimPrefix(strings.ToLower(diffPath), "body.")
	for _, part := range strings.Split(trimmed, ".") {
		if br := strings.IndexByte(part, '['); br >= 0 {
			part = part[:br]
		}
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if mismatch.IsSensitiveKey(part) {
			return true
		}
		switch part {
		case "tenant", "tenant_id", "tenantid",
			"org", "org_id", "orgid", "organization", "organization_id",
			"account", "account_id", "accountid",
			"user", "user_id", "userid", "username", "owner",
			"customer", "customer_id", "customerid",
			"table", "topic", "queue", "operation", "action", "kind",
			"role", "scope":
			return true
		}
	}
	return false
}

// isOutsideWriteEnvOrServiceBodyKey reports whether the leaf segment of a
// body.* diff path names an environment/service/namespace field. Matching only
// the final segment ensures nested fields such as body.Service.ID or
// body.service.started_at are not mistaken for service names.
func isOutsideWriteEnvOrServiceBodyKey(diffPath string) bool {
	trimmed := strings.TrimPrefix(strings.ToLower(diffPath), "body.")
	parts := strings.Split(trimmed, ".")
	if len(parts) == 0 {
		return false
	}
	last := parts[len(parts)-1]
	if br := strings.IndexByte(last, '['); br >= 0 {
		last = last[:br]
	}
	switch strings.TrimSpace(last) {
	case "namespace", "service", "service_name", "servicename", "env", "environment":
		return true
	}
	return false
}

func jsonBodyFieldScalar(body []byte, bodyDotPath string) (string, bool) {
	if len(body) == 0 {
		return "", false
	}
	var root any
	if err := json.Unmarshal(body, &root); err != nil {
		return "", false
	}
	cur := root
	for _, part := range strings.Split(strings.TrimPrefix(bodyDotPath, "body."), ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		v, exists := m[part]
		if !exists {
			found := false
			for k, mv := range m {
				if strings.EqualFold(k, part) {
					v = mv
					found = true
					break
				}
			}
			if !found {
				return "", false
			}
		}
		cur = v
	}
	switch v := cur.(type) {
	case string:
		return strings.TrimSpace(v), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}

func outsideEnvOrServiceDiffBlocked(mockDb integrations.MockMemDb, m *models.Mock, cands []*models.Mock, d strictField) bool {
	recVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Expected))
	liveVal := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Actual))
	// Ask dynamicval first: never block app-made values (UUIDs, timestamps,
	// dates, tokens) or Unclear pairs; only block plain differing words.
	if recVal != "" && liveVal != "" {
		opts := dynamicval.Options{
			FieldName:  d.diff.Path,
			RecordedAt: recordedTimestampOf(m),
			Now:        integrations.AppClockNow(mockDb, time.Now()),
		}
		if v, _, _ := dynamicval.MatchFieldValueVerdict(d.diff.Path, recVal, liveVal, opts); v != dynamicval.VerdictDifferent {
			return false
		}
	}
	seen := make(map[string]struct{}, 2)
	for _, cm := range cands {
		if cm == nil || cm.Spec.HTTPReq == nil {
			continue
		}
		if rv, ok := jsonBodyFieldScalar(recordedBody(cm.Spec.HTTPReq), d.diff.Path); ok && rv != "" {
			seen[rv] = struct{}{}
			if liveVal != "" && rv == liveVal {
				return true
			}
			if len(seen) >= 2 {
				return true
			}
		}
	}
	return false
}

// selectOutsideChangedWriteReceiptFallback is the isolated fallback condition
// for a changed HTTP write outside every open test when NO unused unowned
// recording remains. It serves a used unowned recording (with one Info notice
// per call shape) ONLY when every immutable request property matches (WHO,
// method, host, path, query, headers, body structure) AND either:
//
//	(a) at least two fitting unowned recordings exist with identical HTTP
//	    answers ignoring Date and request/trace id headers (and no echoed
//	    differing request value that fails to match the live request); or
//	(b) a single fitting unowned recording exists whose answer is a pure 2xx
//	    receipt (empty body or "{}").
//
// Otherwise it returns nil (refuse).
func outsideWriteDynamicPathSegmentsOK(recPath, livePath string, opts dynamicval.Options) bool {
	rs := strings.Split(strings.Trim(recPath, "/"), "/")
	ls := strings.Split(strings.Trim(livePath, "/"), "/")
	if len(rs) != len(ls) || len(rs) == 0 {
		return false
	}
	changed := false
	for i := range rs {
		if rs[i] == ls[i] {
			continue
		}
		changed = true
		if v, isCal := matchHTTPDatedPathSegment(rs[i], ls[i], opts); isCal {
			if v == dynamicval.VerdictDifferent {
				return false
			}
			continue
		}
		if isClockDateOrTimePair(rs[i], opts.RecordedAt, ls[i], opts.Now) {
			continue
		}
		if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(rs[i], ls[i], opts); isDated {
			if dv == dynamicval.VerdictDifferent {
				return false
			}
			continue
		}
		if isOutsidePlainNumberedID(rs[i]) && isOutsidePlainNumberedID(ls[i]) {
			return false
		}
		rc := urlSegmentTypeClass(rs[i])
		lc := urlSegmentTypeClass(ls[i])
		if rc != "" && rc == lc {
			continue
		}
		if isOutsideDynamicContainerSeg(rs[i]) && isOutsideDynamicContainerSeg(ls[i]) {
			continue
		}
		return false
	}
	return changed
}

func isOutsideDynamicContainerSeg(s string) bool {
	if len(s) < 8 {
		return false
	}
	hasAlpha, hasDigit := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasAlpha = true
		case c == '-' || c == '_' || c == '.' || c == ':':
		default:
			return false
		}
	}
	return hasAlpha && hasDigit
}

func looksLikeJSONBytes(b []byte) bool {
	trimmed := bytes.TrimSpace(b)
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

func unquoteStrictDiffVal(s string) string {
	s = strings.TrimSpace(s)
	if unq, err := strconv.Unquote(s); err == nil {
		return strings.TrimSpace(unq)
	}
	return s
}

func isOutsideLoginTokenKey(lowerLeaf string) bool {
	return integrations.IsLoginTokenField(lowerLeaf)
}

func isOutsideLoginEphemeralSessionKey(lowerLeaf string) bool {
	return integrations.IsLoginEphemeralSessionField(lowerLeaf)
}

func isOutsideLoginEphemeralHeader(lowerHdr string) bool {
	switch lowerHdr {
	case "amz-sdk-invocation-id", "client-request-id",
		"x-request-id", "x-correlation-id", "x-amzn-trace-id",
		"traceparent", "tracestate", "x-amz-date", "date", "content-length":
		return true
	}
	return false
}

func outsideLoginLeafKey(diffPath string) (string, bool) {
	if !strings.HasPrefix(diffPath, "body.") {
		return "", false
	}
	rest := strings.TrimPrefix(diffPath, "body.")
	if dot := strings.LastIndexByte(rest, '.'); dot >= 0 {
		rest = rest[dot+1:]
	}
	if br := strings.IndexByte(rest, '['); br >= 0 {
		rest = rest[:br]
	}
	rest = strings.ToLower(strings.TrimSpace(rest))
	return rest, rest != ""
}

func isOutsideLoginTokenValue(recVal, liveVal string) bool {
	if liveVal == "" {
		return false
	}
	if strings.Contains(recVal, "[REDACTED]") || authid.IsMasked(recVal) {
		return true
	}
	if strings.Count(liveVal, ".") == 2 && len(liveVal) >= 24 {
		return true
	}
	return len(liveVal) >= 16 && (len(recVal) >= 16 || recVal == "")
}

func isOutsideLoginEphemeralSessionPair(recVal string, recAt time.Time, liveVal string, liveNow time.Time) bool {
	if recVal == "" || liveVal == "" {
		return false
	}
	if isClockDateOrTimePair(recVal, recAt, liveVal, liveNow) {
		return true
	}
	if hasDatedTextNonDateMismatch(recVal, recAt, liveVal, liveNow) {
		return false
	}
	if queryValueTypeClass(recVal) != "" && queryValueTypeClass(recVal) == queryValueTypeClass(liveVal) {
		return true
	}
	// Prefix-plus-timestamp or prefix-plus-random session names such as
	// aws-go-sdk-1735190001 -> aws-go-sdk-1735190009.
	if ri := strings.LastIndexAny(recVal, "-_"); ri > 0 {
		if li := strings.LastIndexAny(liveVal, "-_"); li == ri && recVal[:ri] == liveVal[:li] {
			rs, ls := recVal[ri+1:], liveVal[li+1:]
			if len(rs) >= 6 && len(ls) >= 6 {
				return true
			}
		}
	}
	return false
}

func formHasLoginOrSTSContext(vals url.Values) bool {
	for k := range vals {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isOutsideLoginTokenKey(lk) {
			return true
		}
		switch lk {
		case "grant_type", "rolearn", "role_arn", "client_assertion_type":
			return true
		case "action":
			if vs := vals[k]; len(vs) > 0 && strings.HasPrefix(strings.ToLower(vs[0]), "assumerole") {
				return true
			}
		}
	}
	return false
}

func bodyHasLoginOrSTSContext(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if looksLikeFormEncoded(string(raw)) {
		if f, err := url.ParseQuery(string(raw)); err == nil && formHasLoginOrSTSContext(f) {
			return true
		}
	}
	low := strings.ToLower(string(raw))
	for _, needle := range []string{
		`"jwt"`, `"client_assertion"`, `"assertion"`, `"subject_token"`,
		`"id_token"`, `"webidentitytoken"`, `"web_identity_token"`,
		`"grant_type"`, `"refresh_token"`, `"client_secret"`, `"rolearn"`,
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func outsideFormBodyLoginOnlyDiffs(recBody, liveBody []byte, soleRecordedLogin bool, recAt, liveNow time.Time) (hasLogin, ok bool) {
	rs, ls := string(recBody), string(liveBody)
	if !looksLikeFormEncoded(rs) || !looksLikeFormEncoded(ls) {
		return false, false
	}
	rf, rerr := url.ParseQuery(rs)
	lf, lerr := url.ParseQuery(ls)
	if rerr != nil || lerr != nil || len(rf) != len(lf) || len(rf) == 0 {
		return false, false
	}
	loginCtx := formHasLoginOrSTSContext(rf)
	for k, rvs := range rf {
		lvs, exists := lf[k]
		if !exists || len(rvs) != 1 || len(lvs) != 1 {
			return false, false
		}
		if rvs[0] == lvs[0] {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if isOutsideLoginTokenKey(lk) {
			if integrations.EvalLoginTokenRenewal(rvs[0], lvs[0], soleRecordedLogin) == integrations.LoginTokenServeWithNotice {
				hasLogin = true
				continue
			}
			return false, false
		}
		if isOutsideLoginEphemeralSessionKey(lk) && isOutsideLoginEphemeralSessionPair(rvs[0], recAt, lvs[0], liveNow) {
			if loginCtx {
				hasLogin = true
			}
			continue
		}
		return false, false
	}
	return hasLogin, hasLogin
}

// outsideWriteIsLoginOnlyRepeat reports whether every request difference on an
// outside-of-test changed write is confined to a login/credential token
// renewal (such as Vault Kubernetes login jwt, AWS STS WebIdentityToken,
// Google subject_token, Azure client_assertion, or a login header, including
// masked recorded tokens) plus optional per-attempt SDK request-id or session
// name tokens, with all non-login fields (role, action, amount, customer, etc.)
// equal. This allows an app restarted during replay to re-authenticate against
// its single recorded sign-in while keeping business writes strictly refused.
func outsideWriteIsLoginOnlyRepeatWithCount(input *req, m *models.Mock, diffs []strictField, soleRecordedLogin bool, liveNow time.Time) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(diffs) == 0 {
		return false
	}
	var (
		formParsed bool
		recForm    url.Values
		liveForm   url.Values
	)
	lookupFormVal := func(diffPath string) (string, string) {
		if !formParsed {
			formParsed = true
			if rf, err := url.ParseQuery(string(recordedBody(m.Spec.HTTPReq))); err == nil {
				recForm = rf
			}
			if lf, err := url.ParseQuery(string(input.body)); err == nil {
				liveForm = lf
			}
		}
		key := strings.TrimPrefix(diffPath, "body.")
		var rv, lv string
		if vs := recForm[key]; len(vs) == 1 {
			rv = vs[0]
		}
		if vs := liveForm[key]; len(vs) == 1 {
			lv = vs[0]
		}
		return rv, lv
	}

	loginCtx := bodyHasLoginOrSTSContext(recordedBody(m.Spec.HTTPReq))
	hasLoginDiff := false
	for _, d := range diffs {
		if d.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		p := d.diff.Path
		if strings.HasPrefix(p, "header.") {
			hk := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(p, "header.")))
			if models.IsLoginWallHeader(hk) || isOutsideWriteCredentialHeader(hk) {
				rv := unquoteStrictDiffVal(d.diff.Expected)
				lv := unquoteStrictDiffVal(d.diff.Actual)
				if integrations.EvalLoginTokenRenewal(rv, lv, soleRecordedLogin) != integrations.LoginTokenServeWithNotice {
					return false
				}
				hasLoginDiff = true
				continue
			}
			if isOutsideLoginEphemeralHeader(hk) {
				continue
			}
			return false
		}
		if p == "body" {
			hl, ok := outsideFormBodyLoginOnlyDiffs(recordedBody(m.Spec.HTTPReq), input.body, soleRecordedLogin, recordedTimestampOf(m), liveNow)
			if !ok {
				return false
			}
			if hl {
				hasLoginDiff = true
			}
			continue
		}
		if leaf, ok := outsideLoginLeafKey(p); ok {
			rv := unquoteStrictDiffVal(d.diff.Expected)
			lv := unquoteStrictDiffVal(d.diff.Actual)
			if rv == "" && lv == "" {
				rv, lv = lookupFormVal(p)
			}
			if isOutsideLoginTokenKey(leaf) {
				if integrations.EvalLoginTokenRenewal(rv, lv, soleRecordedLogin) == integrations.LoginTokenServeWithNotice {
					hasLoginDiff = true
					continue
				}
				return false
			}
			if isOutsideLoginEphemeralSessionKey(leaf) && isOutsideLoginEphemeralSessionPair(rv, recordedTimestampOf(m), lv, liveNow) {
				if loginCtx {
					hasLoginDiff = true
				}
				continue
			}
			return false
		}
		return false
	}
	return hasLoginDiff
}

func outsideWriteCredentialMasked(m *models.Mock, n strictNoise) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	k := newStrictKnown(m, n, nil)
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) && !isOutsideWriteCredentialHeader(lk) {
			continue
		}
		if authid.IsMasked(rv) || strings.Contains(rv, "[REDACTED]") || k.redacted(rv) {
			return true
		}
	}
	return false
}

func (h *HTTP) selectOutsideChangedWriteReceiptFallback(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	cands []*models.Mock,
) *models.Mock {
	if len(cands) == 0 || input == nil || integrations.MockReplaySession(mockDb) {
		return nil
	}
	if len(h.byteEqualBodyMatches(input.body, cands)) == 0 || len(input.body) == 0 {
		if exactInSet, _ := findExactHTTPMatchInRecordedSet(mockDb, input, live); exactInSet {
			hasExactInCands := false
			livePath := normalizeExactPath(input.url.Path)
			liveQuery := input.url.Query()
			for _, m := range cands {
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if mp, okP := recordedURLPath(m.Spec.HTTPReq.URL); okP && normalizeExactPath(mp) == livePath &&
					bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body) &&
					recordedQueryEqual(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams, liveQuery) {
					hasExactInCands = true
					break
				}
			}
			if !hasExactInCands {
				return nil
			}
		}
	}
	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	liveHostKnown := recordedSetHasDestinationCtx(ctx, mockDb, cands, live)
	liveH := buildLiveHeaderLower(input.header)
	liveLoginKnownInCands := anyFitHasExactLogin(cands, liveH)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	namelessPersonPref := livePerson == "" && h.namelessPersonPreferred(input, cands)
	livePersonKnownInCands := false
	var readableLoginGuard *outsideWriteReadableLoginGuard
	ensureLoginGuard := func() *outsideWriteReadableLoginGuard {
		if readableLoginGuard == nil {
			readableLoginGuard = h.newOutsideWriteReadableLoginGuard(input, live, mockDb, n, cands, liveH, nil, nil)
		}
		return readableLoginGuard
	}
	if livePerson != "" {
		for _, m := range cands {
			if m == nil || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) {
				continue
			}
			if string(m.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
				continue
			}
			if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
				continue
			}
			if !outsideWriteTenantHeadersMatch(input, m, n) && ensureLoginGuard().blocksDiffTenant(input, m, n) {
				continue
			}
			if h.cachedMockPerson(m) == livePerson {
				livePersonKnownInCands = true
				break
			}
		}
	}

	type fitEntry struct {
		mock         *models.Mock
		diffs        []strictField
		hostTier     int
		loginRank    int
		personRank   int
		workloadRank int
		loginOnly    bool
	}
	fitting := make([]fitEntry, 0, len(cands))
	var refNonLoginResp *models.HTTPResp
	soleLogin := countDistinctUnreadableLoginsAtRoute(cands, input) <= 1
	mayBeLogin := requestHasOutsideLoginOrEphemeralKey(input)
	fastProtectedSkip := !mayBeLogin && len(input.body) > 0 && n.body.Empty() && !envrewrite.Active(ctx)
	for _, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if fastProtectedSkip && !httpMockHasRequestNoise(m) && len(m.Spec.ReqBodyNoise) == 0 && len(m.Spec.Clocks) == 0 {
			if diffKey, differed := plainFlatJSONFirstDiffKey(recordedBody(m.Spec.HTTPReq), input.body); differed && diffKey != "" && isOutsideWriteRoutingBodyKey("body."+diffKey) {
				continue
			}
		}
		if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
			continue
		}
		ht := outsideWriteHostTier(live, m, liveHostKnown)
		if ht < 0 {
			continue
		}
		if !outsideWriteTenantHeadersMatch(input, m, n) && ensureLoginGuard().blocksDiffTenant(input, m, n) {
			continue
		}
		lr, _ := outsideWriteLoginRank(input, m, n)
		if lr >= 2 {
			if ensureLoginGuard().blocksDiffReadable(m) {
				continue
			}
		}
		if liveLoginKnownInCands && lr > 0 && !anyFitHasExactLogin([]*models.Mock{m}, liveH) && !outsideWriteCredentialMasked(m, n) {
			continue
		}
		pr := 0
		cp := h.cachedMockPerson(m)
		if livePerson != "" {
			if livePersonKnownInCands && cp != "" && cp != livePerson {
				continue
			}
			if cp != livePerson {
				pr = 1
			}
		} else if namelessPersonPref && cp != "" {
			pr = 1
		}
		wr := outsideWorkloadBodyClaimDiffs(input, m)
		diffs := strictDiff(ctx, input, live, m, n)
		liveNow := integrations.AppClockNow(mockDb, time.Now())
		loginOnly := outsideWriteIsLoginOnlyRepeatWithCount(input, m, diffs, soleLogin, liveNow)
		hasReqOrLoginNoise := httpMockHasRequestNoise(m) || (len(m.Noise) > 0 && mockHasRedactedOutsideLoginHeader(m))
		if !loginOnly && (len(diffs) == 0 || hasReqOrLoginNoise || len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Clocks) > 0 || !n.body.Empty()) {
			rawMock := m.ShallowCopy()
			rawMock.Noise = nil
			rawMock.Spec.ReqBodyNoise = nil
			rawMock.Spec.Clocks = nil
			rawDiffs := strictDiff(ctx, input, live, rawMock, strictNoise{header: n.header, headerPats: n.headerPats})
			rawSole := soleLogin || (len(diffs) == 0 && hasReqOrLoginNoise)
			if outsideWriteIsLoginOnlyRepeatWithCount(input, rawMock, rawDiffs, rawSole, liveNow) {
				loginOnly = true
				diffs = rawDiffs
			}
		}
		if loginOnly {
			fitting = append(fitting, fitEntry{mock: m, diffs: diffs, hostTier: ht, loginRank: lr, personRank: pr, workloadRank: wr, loginOnly: true})
			continue
		}
		if len(diffs) == 0 {
			continue
		}
		if !isReadOnlyHTTPInput(input) && httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, true) {
			continue
		}
		pureReceipt := !m.HasSpilledResponse() && isHTTPPureReceiptResponse(m.Spec.HTTPResp)
		allAllowedValueChanges := true
		for _, d := range diffs {
			if d.diff.Kind != models.DiffKindValueChanged || outsideProtectedBodyDiffBlocked(mockDb, m, d) || (isOutsideWriteEnvOrServiceBodyKey(d.diff.Path) && outsideEnvOrServiceDiffBlocked(mockDb, m, cands, d)) {
				allAllowedValueChanges = false
				break
			}
			if strings.HasPrefix(d.diff.Path, "body.") {
				recVal := unquoteStrictDiffVal(d.diff.Expected)
				liveVal := unquoteStrictDiffVal(d.diff.Actual)
				if hasDatedTextNonDateMismatch(recVal, recordedTimestampOf(m), liveVal, liveNow) {
					allAllowedValueChanges = false
					break
				}
				continue
			}
			if d.diff.Path == "body" && pureReceipt {
				recBody := recordedBody(m.Spec.HTTPReq)
				if !looksLikeJSONBytes(recBody) && !looksLikeJSONBytes(input.body) {
					continue
				}
			}
			if d.diff.Path == "path" && pureReceipt && input.url != nil {
				recPath, _ := recordedStrictURL(m)
				pathOpts := dynamicval.Options{
					RecordedAt: recordedTimestampOf(m),
					Now:        integrations.AppClockNow(mockDb, time.Now()),
				}
				if outsideWriteDynamicPathSegmentsOK(recPath, input.url.Path, pathOpts) {
					continue
				}
			}
			if strings.HasPrefix(d.diff.Path, "query.") && pureReceipt {
				recVal := unquoteStrictDiffVal(d.diff.Expected)
				liveVal := unquoteStrictDiffVal(d.diff.Actual)
				recAt := recordedTimestampOf(m)
				if isClockDateOrTimePair(recVal, recAt, liveVal, liveNow) ||
					isDatedTextAllowedPair(recVal, recAt, liveVal, liveNow) ||
					(!hasDatedTextNonDateMismatch(recVal, recAt, liveVal, liveNow) &&
						(!isOutsidePlainNumberedID(recVal) || !isOutsidePlainNumberedID(liveVal)) &&
						queryValueTypeClass(recVal) != "" && queryValueTypeClass(recVal) == queryValueTypeClass(liveVal)) {
					continue
				}
			}
			allAllowedValueChanges = false
			break
		}
		if !allAllowedValueChanges {
			continue
		}
		if !mayBeLogin {
			candResp := httpRespOf(m)
			if refNonLoginResp == nil {
				if candResp == nil {
					return nil
				}
				refNonLoginResp = candResp
			} else if candResp == nil || !httpOutsideResponsesEqualIgnoringReceiptHeaders(refNonLoginResp, candResp) {
				// Two non-login candidates already carry distinct responses;
				// the post-loop uniform-receipt check will always return nil.
				return nil
			}
		}
		fitting = append(fitting, fitEntry{mock: m, diffs: diffs, hostTier: ht, loginRank: lr, personRank: pr, workloadRank: wr})
	}
	if len(fitting) == 0 {
		return nil
	}
	loginFitting := make([]fitEntry, 0, len(fitting))
	for _, fe := range fitting {
		if fe.loginOnly {
			loginFitting = append(loginFitting, fe)
		}
	}
	if len(loginFitting) > 0 {
		fitting = loginFitting
	} else {
		if len(fitting) == 1 {
			if !isHTTPPureReceiptResponse(httpRespOf(fitting[0].mock)) {
				return nil
			}
		} else {
			refResp := httpRespOf(fitting[0].mock)
			if refResp == nil {
				return nil
			}
			for _, fe := range fitting[1:] {
				feResp := httpRespOf(fe.mock)
				if feResp == nil || !httpOutsideResponsesEqualIgnoringReceiptHeaders(refResp, feResp) {
					return nil
				}
			}
			for _, fe := range fitting {
				if responseEchoesUnmatchedRequestDiff(refResp, fe.diffs) {
					return nil
				}
			}
		}
	}
	if livePerson != "" && len(fitting) > 1 {
		candPersons := make([]string, len(fitting))
		for i, fe := range fitting {
			candPersons[i] = h.cachedMockPerson(fe.mock)
		}
		if idxs, matched := models.FilterPersonCandidates(livePerson, candPersons); matched && len(idxs) > 0 {
			filtered := make([]fitEntry, 0, len(idxs))
			for _, idx := range idxs {
				filtered = append(filtered, fitting[idx])
			}
			fitting = filtered
		}
	}
	sort.SliceStable(fitting, func(i, j int) bool {
		if fitting[i].loginOnly != fitting[j].loginOnly {
			return fitting[i].loginOnly
		}
		if fitting[i].hostTier != fitting[j].hostTier {
			return fitting[i].hostTier < fitting[j].hostTier
		}
		if fitting[i].personRank != fitting[j].personRank {
			return fitting[i].personRank < fitting[j].personRank
		}
		if fitting[i].workloadRank != fitting[j].workloadRank {
			return fitting[i].workloadRank < fitting[j].workloadRank
		}
		if fitting[i].loginRank != fitting[j].loginRank {
			return fitting[i].loginRank < fitting[j].loginRank
		}
		return recordedBefore(fitting[i].mock, fitting[j].mock)
	})
	ctx = withHTTPMayServeStateFromStrictNoise(ctx, mockDb, input, n)
	var picked *models.Mock
	var pickedEntry fitEntry
	for _, fe := range fitting {
		if httpFinalMayServe(ctx, mockDb, input, fe.mock, cands) {
			picked = fe.mock
			pickedEntry = fe
			break
		}
	}
	if picked == nil {
		return nil
	}
	if pickedEntry.loginOnly {
		integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     integrations.UncertainKindChangedValue,
			MockName: picked.Name,
			Field:    firstLoginDiffField(pickedEntry.diffs),
			Reason:   "renewed login token",
		})
	}
	if pairsTracker := h.headerPreferencePairsFor(mockDb); pairsTracker != nil && h.Logger != nil {
		if pickedEntry.loginOnly {
			shapeKey := "outside_write_signin_repeat:" + noticeRouteKey(input, picked)
			if pairsTracker.EmitNoticeOnce(shapeKey) {
				h.Logger.Info("HTTP replay notice: outside-of-test sign-in answered from used recording after token renewal (reported once per call shape; values omitted)",
					zap.String("route", noticeRouteKey(input, picked)),
					zap.Int("fittingRecordings", len(fitting)))
			}
		} else {
			shapeKey := "outside_write_receipt:" + noticeRouteKey(input, picked)
			if pairsTracker.EmitNoticeOnce(shapeKey) {
				h.Logger.Info("HTTP replay notice: outside-of-test changed write answered from used receipt recording (reported once per call shape; values omitted)",
					zap.String("route", noticeRouteKey(input, picked)),
					zap.Int("fittingRecordings", len(fitting)))
			}
		}
	}
	return picked
}

func mockHasRedactedOutsideLoginHeader(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) && !isOutsideWriteCredentialHeader(lk) {
			continue
		}
		if httpLoginHeaderRedactedForMock(m, lk, rv) {
			return true
		}
	}
	return false
}

var mockPersonHashSeed = maphash.MakeSeed()

type mockPersonCacheEntry struct {
	bodyLen      int
	bodyHash     uint64
	authHash     uint64
	authRedacted bool
	person       string
}

type mockPersonCache struct {
	mu sync.RWMutex
	m  map[string]mockPersonCacheEntry
}

func mockAuthHeaderValue(headers map[string]string) string {
	for k, v := range headers {
		if strings.EqualFold(k, "authorization") || strings.EqualFold(k, ":authorization") {
			return v
		}
	}
	return ""
}

func hashPersonString(s string) uint64 {
	var hh maphash.Hash
	hh.SetSeed(mockPersonHashSeed)
	_, _ = hh.WriteString(s)
	return hh.Sum64()
}

func (h *HTTP) cachedMockPerson(m *models.Mock) string {
	if m == nil || m.Spec.HTTPReq == nil {
		return ""
	}
	req := m.Spec.HTTPReq
	authVal := mockAuthHeaderValue(req.Header)
	authRedacted := authVal != "" && httpLoginHeaderRedactedForMock(m, "authorization", authVal)
	reqHeaders := req.Header
	if authRedacted {
		reqHeaders = nil
	}
	if req.BodyUndecoded || h == nil || m.Name == "" {
		return models.RequestPersonIdentity(reqHeaders, string(recordedBody(req)))
	}
	bodyLen := len(req.Body)
	bodyHash := hashPersonString(req.Body)
	authHash := hashPersonString(authVal)
	h.personCache.mu.RLock()
	if e, ok := h.personCache.m[m.Name]; ok && e.bodyLen == bodyLen && e.bodyHash == bodyHash && e.authHash == authHash && e.authRedacted == authRedacted {
		h.personCache.mu.RUnlock()
		return e.person
	}
	h.personCache.mu.RUnlock()

	person := models.RequestPersonIdentity(reqHeaders, req.Body)

	h.personCache.mu.Lock()
	if h.personCache.m == nil {
		h.personCache.m = make(map[string]mockPersonCacheEntry, 64)
	} else if len(h.personCache.m) >= 8192 {
		clear(h.personCache.m)
	}
	h.personCache.m[m.Name] = mockPersonCacheEntry{
		bodyLen:      bodyLen,
		bodyHash:     bodyHash,
		authHash:     authHash,
		authRedacted: authRedacted,
		person:       person,
	}
	h.personCache.mu.Unlock()
	return person
}

func (h *HTTP) namelessPersonPreferred(input *req, fits []*models.Mock) bool {
	if input == nil || len(fits) <= 1 {
		return false
	}
	anyExactBody := false
	namelessExactBody := false
	hasNameless := false
	hasNamed := false
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		exactBody := bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body)
		if exactBody {
			anyExactBody = true
		}
		if h.cachedMockPerson(m) == "" {
			hasNameless = true
			if exactBody {
				namelessExactBody = true
			}
		} else {
			hasNamed = true
		}
	}
	if !hasNameless || !hasNamed {
		return false
	}
	if anyExactBody && !namelessExactBody {
		return false
	}
	return true
}

func (h *HTTP) filterMocksByRequestPerson(input *req, fits []*models.Mock) ([]*models.Mock, bool) {
	if input == nil || len(fits) <= 1 {
		return fits, false
	}
	livePerson := models.RequestPersonIdentity(buildLiveHeaderLower(input.header), string(input.body))
	if livePerson == "" {
		if !h.namelessPersonPreferred(input, fits) {
			return fits, false
		}
		nameless := make([]*models.Mock, 0, len(fits))
		for _, m := range fits {
			if h.cachedMockPerson(m) == "" {
				nameless = append(nameless, m)
			}
		}
		if len(nameless) > 0 && len(nameless) < len(fits) {
			return nameless, true
		}
		return fits, false
	}
	candPersons := make([]string, len(fits))
	for i, m := range fits {
		candPersons[i] = h.cachedMockPerson(m)
	}
	idxs, matched := models.FilterPersonCandidates(livePerson, candPersons)
	if !matched || len(idxs) == 0 {
		return fits, false
	}
	out := make([]*models.Mock, 0, len(idxs))
	for _, idx := range idxs {
		out = append(out, fits[idx])
	}
	return out, true
}

// isMaskedBodySignInIndistinguishable reports whether input carries a readable
// non-workload sign-in body token (for example OBO assertion or Google
// credential) while every matching recording in fits had its token masked by
// obfuscation noise so the recording cannot distinguish who is who.
func (h *HTTP) isMaskedBodySignInIndistinguishable(input *req, fits []*models.Mock) bool {
	if input == nil || len(input.body) == 0 || len(fits) == 0 {
		return false
	}
	tok, ok := models.ExtractBodyTokenJWT(string(input.body))
	if !ok || models.ReadableTokenPerson(tok) == "" {
		return false
	}
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil {
			return false
		}
		if !httpMockHasRequestNoise(m) && len(m.Spec.ReqBodyNoise) == 0 {
			return false
		}
		if h.cachedMockPerson(m) != "" {
			return false
		}
	}
	return true
}

func earliestRecordedSameDest(live destination, fits []*models.Mock) []*models.Mock {
	var sameDest []*models.Mock
	for _, m := range fits {
		if m != nil && sameDestination(live, recordedDestination(m)) {
			sameDest = append(sameDest, m)
		}
	}
	pool := fits
	if len(sameDest) > 0 {
		pool = sameDest
	}
	out := append(make([]*models.Mock, 0, len(pool)), pool...)
	sort.SliceStable(out, func(i, j int) bool { return recordedBefore(out[i], out[j]) })
	return out
}

func extractLiveWorkloadToken(input *req) (string, bool) {
	if input == nil {
		return "", false
	}
	if tok, ok := models.ExtractBodyTokenJWT(string(input.body)); ok {
		if _, isWL := models.WorkloadTokenSubject(tok); isWL {
			return tok, true
		}
	}
	for k, vs := range input.header {
		if strings.EqualFold(k, "authorization") && len(vs) > 0 {
			if _, isWL := models.WorkloadTokenSubject(vs[0]); isWL {
				return vs[0], true
			}
		}
	}
	return "", false
}

func extractRecordedWorkloadToken(m *models.Mock) (string, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return "", false
	}
	if tok, ok := models.ExtractBodyTokenJWT(string(recordedBody(m.Spec.HTTPReq))); ok {
		if _, isWL := models.WorkloadTokenSubject(tok); isWL {
			return tok, true
		}
	}
	if auth := mockAuthHeaderValue(m.Spec.HTTPReq.Header); auth != "" {
		if _, isWL := models.WorkloadTokenSubject(auth); isWL {
			return auth, true
		}
	}
	return "", false
}

func outsideWorkloadBodyClaimDiffs(input *req, m *models.Mock) int {
	liveTok, okL := extractLiveWorkloadToken(input)
	if !okL {
		return 0
	}
	recTok, okR := extractRecordedWorkloadToken(m)
	if !okR || !models.BothWorkloadTokens(recTok, liveTok) {
		return 4
	}
	return countWorkloadTokenClaimDiffs(recTok, liveTok)
}

func narrowMocksByWorkloadSA(input *req, cands []*models.Mock) []*models.Mock {
	if len(cands) <= 1 {
		return cands
	}
	if _, ok := extractLiveWorkloadToken(input); !ok {
		return cands
	}
	bestDiff := -1
	var best []*models.Mock
	for _, m := range cands {
		d := outsideWorkloadBodyClaimDiffs(input, m)
		if bestDiff < 0 || d < bestDiff {
			bestDiff = d
			best = []*models.Mock{m}
		} else if d == bestDiff {
			best = append(best, m)
		}
	}
	if len(best) > 0 {
		return best
	}
	return cands
}

// statesHTTPLifetimes reports whether the recording being replayed states its
// HTTP mocks' lifetimes (models.MetadataLifetimeKey), so its HTTP calls are
// served to their own test only: an HTTP mock of the compared pool says so,
// or the mock db does (integrations.StatesLifetimes).
func statesHTTPLifetimes(mockDb integrations.MockMemDb, compared []*models.Mock) bool {
	for _, m := range compared {
		if m != nil && m.Kind == models.HTTP && m.StatesLifetime() {
			return true
		}
	}
	return integrations.StatesLifetimes(mockDb, models.HTTP)
}

// buildHTTPMismatchReportOf is buildHTTPMismatchReport without the hint for a
// call shared across tests; closest is the recording the report names the
// call against (nil: none), whose redacted places the report redacts.
//
// places are those the report is redacted by (poolPlaces), for the hint
// buildHTTPMismatchReport adds. When the pool cannot be read, the summary
// names the call's path by its shape only (shapeSummary): keploy cannot tell
// there which segment holds a secret.
func (h *HTTP) buildHTTPMismatchReportOf(ctx context.Context, request *http.Request, liveBody []byte, mockDb integrations.MockMemDb, httpMocks []*models.Mock, headerNoise, userBodyNoise map[string][]string, urlNoise []string, autoURLDynamic bool, diag *matchDiag) (r *models.MockMismatchReport, places redactedPlaces) {
	// Defensive: this diagnostic builder and its callees (pickClosestCandidate,
	// renderLiveRequest) — plus decode.go's 502 error line — dereference
	// request.URL throughout. http.ReadRequest always sets a non-nil URL on the
	// live path, but normalize here so a hand-built request (tests / future
	// callers) can never panic the agent on the error path.
	if request.URL == nil {
		request.URL = &url.URL{}
	}
	// The report names the operation the call carries in a field of its
	// own (MockMismatchReport.Operation), never in its summary. Every
	// return below builds a report.
	liveOp := liveOperation(request, liveBody)
	exact := exactMatchingForCtx(ctx, mockDb)
	defer func() {
		if r == nil {
			return
		}
		r.Operation = liveOp
		if ann := integrations.WindowMissAnnotation(mockDb, models.HTTP); ann != "" {
			if r.Diff != "" {
				r.Diff += "\n" + ann
			} else {
				r.Diff = ann
			}
		}
	}()
	// Destination identifies WHICH upstream this missed call targeted; the same
	// method+path can hit several hosts. Host header first, URL authority next.
	dest := request.Host
	if dest == "" {
		dest = request.URL.Host
	}
	if httpMocks == nil && (diag == nil || len(diag.schemaMatched) == 0) {
		// Mirror match()'s pool-merging + ordering strategy so
		// mismatch diagnostics see the same candidate set in the
		// same order the matcher saw. Per-test FIRST, session second.
		perTestMocks, err := mockDb.GetPerTestMocksInWindow()
		if err != nil {
			return withRoutePlacesFor(mismatch.NewReport(mismatch.ProtocolHTTP, shapeSummary(request)).
				WithDestination(dest).
				WithNextSteps("Failed to read mock database. Check logs for errors and retry.").Build(), request, nil, nil, variableTable(mockDb), unreadPlaces(), exact), unreadPlaces()
		}
		sessionMocks, err := mockDb.GetSessionMocks()
		if err != nil {
			return withRoutePlacesFor(mismatch.NewReport(mismatch.ProtocolHTTP, shapeSummary(request)).
				WithDestination(dest).
				WithNextSteps("Failed to read mock database. Check logs for errors and retry.").Build(), request, nil, nil, variableTable(mockDb), unreadPlaces(), exact), unreadPlaces()
		}
		mocks := make([]*models.Mock, 0, len(perTestMocks)+len(sessionMocks))
		mocks = append(mocks, perTestMocks...)
		mocks = append(mocks, sessionMocks...)
		httpMocks = FilterHTTPMocks(mocks)
	}

	if diag != nil && diag.answered != nil {
		// Each recording of the call the stateful walk holds has answered
		// (servedWalk): the miss names the last, and no request diff, as
		// the call is that recording's. Its path shows the segments that
		// recording redacted redacted.
		last := diag.answered.lastMock
		places := heldPlaces(mockDb, last, diag.pool, request.URL.EscapedPath())
		return withRoutePlacesFor(mismatch.NewReport(mismatch.ProtocolHTTP, places.summary(request.Method, request.URL.EscapedPath())).
			WithDestination(dest).
			WithComparedDestinations(comparedDestinations(diag.pool, diag.candidates)).
			WithPhase(diag.phase, diag.candidates).
			WithClosest(diag.answered.last, nil).
			WithDiff(diag.answered.why()).
			WithNextSteps(diag.answered.next()).Build(), request, last, diag.pool, variableTable(mockDb), places, exact), places
	}
	if diag != nil && diag.variable != nil {
		// A variable's place counts the segments of the escaped path
		// (variables.go), so this miss names its path escaped too: a %2F
		// stays inside its segment, and the place names the segment the
		// miss's shape writes {} (models.MissShape).
		return variableMismatchReport(request, liveBody, dest, diag, httpMocks, mockDb)
	}

	phase := models.MatchPhaseExhausted
	candidateCount := len(httpMocks)
	var schemaSurvivors []*models.Mock
	if diag != nil {
		if diag.phase != "" {
			phase = diag.phase
		}
		if diag.candidates > 0 {
			candidateCount = diag.candidates
		}
		schemaSurvivors = diag.schemaMatched
	}

	if candidateCount == 0 && len(schemaSurvivors) == 0 {
		// No recording is left to compare: the call is named redacted by
		// the places of those of the set that answered before (heldPlaces),
		// as it is sent when none redacted anything.
		places := heldPlaces(mockDb, nil, nil, request.URL.EscapedPath())
		return withRoutePlacesFor(mismatch.NewReport(mismatch.ProtocolHTTP, places.summary(request.Method, request.URL.EscapedPath())).
			WithDestination(dest).
			WithPhase(models.MatchPhaseNoMocks, 0).Build(), request, nil, nil, variableTable(mockDb), places, exact), places
	}

	// Does anything the matcher just compared against even target this
	// upstream? Answered from the compared set and nothing else — see
	// comparedDestinations for why the wider "was it ever recorded?" question
	// is not asked.
	//
	// diag.pool is the set match() literally walked, so it is preferred over
	// httpMocks: on the schema-survivor path httpMocks is nil (the pool is
	// deliberately not reloaded, the diff comes from the survivors), and on
	// the other path httpMocks is a fresh re-read that a concurrent
	// consumption on another connection can have shrunk since the match. Only
	// the caller-supplied / re-read pool is used when the diag carries none —
	// a hand-built diag in a test, or diag == nil.
	comparedPool := httpMocks
	if diag != nil && diag.pool != nil {
		comparedPool = diag.pool
	}
	comparedDests := comparedDestinations(comparedPool, candidateCount)

	// Pick the candidate to diff against. Preference order:
	//  1. a schema-match survivor (method+path+keys already matched — the
	//     interesting drift is in query values, headers, or the body)
	//  2. the lowest-Levenshtein "METHOD path" mock from the pool.
	if diag != nil && diag.closest != nil && diag.closest.Spec.HTTPReq != nil {
		// Under the proven switch: the strict comparison's closest recording,
		// and the fields it found differ.
		places := heldPlaces(mockDb, diag.closest, comparedPool, request.URL.EscapedPath())
		sr := strictMismatchReport(request, liveBody, dest, diag, comparedDests, phase, candidateCount, places, integrations.AppClockNow(mockDb, time.Now()))
		if sr != nil {
			// The strict comparison names a recording of another route
			// (method, destination, path) only as a schema miss
			// (strict.go, answeredDiag).
			sr.ClosestOnAnotherRoute = phase == models.MatchPhaseSchema
		}
		return withRoutePlacesFor(sr, request, diag.closest, comparedPool, variableTable(mockDb), places, exact), places
	}
	closestPool := httpMocks
	if diag != nil && diag.live != nil {
		// Under the proven switch the closest recorded request is one to
		// the same place, when there is one: a diff against another
		// upstream's request explains nothing.
		if same := sameDestinationMocks(*diag.live, httpMocks); len(same) > 0 {
			closestPool = same
		}
	}
	closestMock := pickClosestCandidate(request, liveOp, schemaSurvivors, closestPool)
	if closestMock == nil || closestMock.Spec.HTTPReq == nil {
		// Named redacted by the places of every recording compared.
		places := heldPlaces(mockDb, nil, comparedPool, request.URL.EscapedPath())
		return withRoutePlacesFor(mismatch.NewReport(mismatch.ProtocolHTTP, places.summary(request.Method, request.URL.EscapedPath())).
			WithDestination(dest).
			WithComparedDestinations(comparedDests).
			WithPhase(phase, candidateCount).Build(), request, nil, comparedPool, variableTable(mockDb), places, exact), places
	}
	// The call the field diffs are computed from: under exact matching a
	// closest mock with variables is diffed with its recorded values at their
	// places, so a variable's place is never named as the difference. The
	// report still renders the call as it was received.
	diffReq, diffBody := request, liveBody
	if exact {
		diffReq, diffBody = asRecordedForDiff(request, liveBody, closestMock)
	}

	mockReq := closestMock.Spec.HTTPReq
	var fieldDiffs []models.MockFieldDiff
	if diag != nil && diag.live != nil {
		fieldDiffs = append(fieldDiffs, destinationDiff(*diag.live, closestMock)...)
	}

	// method / path pseudo-fields
	if string(mockReq.Method) != diffReq.Method {
		fieldDiffs = append(fieldDiffs, models.MockFieldDiff{
			Path: "method", Kind: models.DiffKindValueChanged,
			Expected: string(mockReq.Method), Actual: diffReq.Method,
		})
	}
	mockPath := mockReq.URL
	var mockQuery url.Values
	if parsed, err := parseRecordedURL(mockReq.URL); err == nil {
		mockPath = parsed.Path
		mockQuery = parsed.Query()
	}
	if mockPath != diffReq.URL.Path {
		fieldDiffs = append(fieldDiffs, models.MockFieldDiff{
			Path: "path", Kind: models.DiffKindValueChanged,
			Expected: mockPath, Actual: diffReq.URL.Path,
		})
	}

	// Recorded URLParams take precedence over the parsed URL query (some
	// recorders store params only there); fall back to the parsed query.
	recordedQuery := map[string][]string{}
	if len(mockReq.URLParams) > 0 {
		for k, v := range mockReq.URLParams {
			recordedQuery[k] = []string{v}
		}
	} else {
		recordedQuery = mockQuery
	}
	fieldDiffs = append(fieldDiffs, mismatch.QueryParamDiffs(recordedQuery, diffReq.URL.Query())...)
	absentVerdict := integrations.AbsentVerdictFor(mockDb, closestMock)
	absentNames := integrations.AbsentNamesFor(mockDb)
	absentBucket := absentHeaderBucketFrom(ctx)
	for _, d := range mismatch.HeaderKeyDiffs(mockReq.Header, diffReq.Header, headerNoise) {
		if name, ok := strings.CutPrefix(d.Path, "header."); ok {
			switch d.Kind {
			case models.DiffKindMissingInLive:
				if recVal, ok := mockReq.Header[name]; ok {
					lk := strings.ToLower(name)
					verdict := integrations.AbsentVerdictNotGoverned
					if absentVerdict != nil {
						verdict = absentVerdict(lk, recVal)
					}
					if verdict == integrations.AbsentVerdictExcused {
						continue
					}
					if _, excused := envrewrite.MatchOutgoingHeader(ctx, name, recVal, "", true, false, closestMock.Spec.Metadata); excused {
						continue
					}
					if verdict != integrations.AbsentVerdictRefused && !envrewrite.RecognizesOutgoingHeader(ctx, name, recVal, closestMock.Spec.Metadata) {
						if (absentNames != nil && absentNames(lk)) || absentBucket.Excuses(lk, dest) {
							continue
						}
					}
				}
			case models.DiffKindMissingInMock:
				if liveVals, ok := diffReq.Header[name]; ok {
					if _, excused := envrewrite.MatchOutgoingHeader(ctx, name, "", strings.Join(liveVals, ","), false, true, closestMock.Spec.Metadata); excused {
						continue
					}
				}
			}
		}
		fieldDiffs = append(fieldDiffs, d)
	}
	// Without the proven switch the schema phase also refuses a recording on
	// its Content-Type's media type and its body's type, whatever keploy.yml's
	// noise says: the miss names them, and the hint offers no noise for them.
	// (Under the switch the strict comparison reads both, noise aware.)
	var schemaTyped []string
	if !exact {
		for _, d := range h.schemaTypeDiffs(mockReq, diffReq.Header, diffBody) {
			fieldDiffs = append(fieldDiffs, d)
			schemaTyped = append(schemaTyped, d.Path)
		}
	}

	places = heldPlaces(mockDb, closestMock, comparedPool, request.URL.EscapedPath())

	// Body diffs: JSON bodies get field-level diffs using the same noise sets
	// strict enforcement applies: user body noise keeps full-ignore / pattern
	// semantics, while learned req_body_noise is type-strict so value drift
	// stays ignored but a missing field or type change is still named.
	// Value redaction runs inside the diff builder BEFORE the 256-byte cut so
	// placeholders and secrets of any length are never truncated before
	// anchored noise patterns or secret regexes inspect them.
	if len(diffBody) > 0 && pkg.IsJSON([]byte(mockReq.Body)) && pkg.IsJSON(diffBody) {
		ignore, typeStrict := mocknoise.StrictNoise(userBodyNoise, closestMock.Spec.ReqBodyNoise)
		fieldDiffs = append(fieldDiffs, mismatch.JSONBodyDiffsWithTypeStrictRedacted(mockReq.Body, string(diffBody), ignore, typeStrict, places.shouldRedactValue)...)
	}

	// A refusal under strict enforcement without the switch (the switch's
	// own is reported above) can be of a field keploy.yml's request-body
	// patterns guard, a side's value outside them (PatternDrift,
	// StrictReject): the miss names it, the patterns and that side, as the
	// switch's does. Its diff replaces any lossy kernel diff at the same path
	// (e.g. folded array elements or a shape change) so the diff and its
	// FieldReasons always agree.
	var guarded []strictField
	if phase == models.MatchPhaseStrict {
		guarded = patternRefusals(closestMock, request.Header, liveBody, userBodyNoise)
		type diffKey struct {
			path string
			kind models.MockFieldDiffKind
		}
		seen := make(map[diffKey]bool, len(guarded))
		replaced := make(map[string]bool, len(guarded))
		for _, f := range guarded {
			key := diffKey{path: f.diff.Path, kind: f.diff.Kind}
			if seen[key] {
				continue
			}
			seen[key] = true
			diff := f.diff
			if diff.Kind == models.DiffKindTypeChanged {
				fieldDiffs = slices.DeleteFunc(fieldDiffs, func(d models.MockFieldDiff) bool {
					return matcher.HasAncestorPath(d.Path, []string{diff.Path})
				})
			}
			if !replaced[diff.Path] {
				replaced[diff.Path] = true
				if idx := slices.IndexFunc(fieldDiffs, func(d models.MockFieldDiff) bool { return d.Path == diff.Path }); idx >= 0 {
					if diff.Kind == fieldDiffs[idx].Kind {
						if diff.Expected == "" {
							diff.Expected = fieldDiffs[idx].Expected
						}
						if diff.Actual == "" {
							diff.Actual = fieldDiffs[idx].Actual
						}
						if diff.Kind == models.DiffKindTypeChanged &&
							matchesTypeKind(fieldDiffs[idx].Expected, diff.Expected) &&
							matchesTypeKind(fieldDiffs[idx].Actual, diff.Actual) {
							diff.Expected = fieldDiffs[idx].Expected
							diff.Actual = fieldDiffs[idx].Actual
						}
					}
					fieldDiffs[idx] = diff
					continue
				}
			}
			fieldDiffs = append(fieldDiffs, diff)
		}
		// The strict check compares JSON bodies both ways and whole
		// (filterStrictNoiseMatches): a field it refused at that the
		// diffs above do not name (an array element before the last, a
		// learned field of another type) is named too, by its path alone.
		// A form is refused only by the patterns that guard it (named
		// above); its other fields are no reason. (A call that is not JSON
		// against a JSON recording differs whole, which names no field.)
		// A field only one side holds is named missing on the other
		// (sides.kind), any other as changed in value.
		if pkg.IsJSON([]byte(mockReq.Body)) {
			live := mocknoise.NewJSONBody(diffBody)
			recorded, _ := h.ownBodies.read(closestMock) // mockReq is its request
			oneSide := fieldsOnOneSide(closestMock, recorded.json(), live)
			for _, p := range h.bodyFieldsDiffering(closestMock, live, userBodyNoise) {
				if !slices.ContainsFunc(fieldDiffs, func(d models.MockFieldDiff) bool { return d.Path == p }) {
					fieldDiffs = append(fieldDiffs, models.MockFieldDiff{Path: p, Kind: oneSide[p].kind()})
				}
			}
		}
	}

	// Redact secret / obfuscated values out of the structured diffs before they
	// are attached — they (and the Diff string derived from them) are persisted
	// into the report YAML and the platform API.
	redactFieldDiffs(fieldDiffs, places, diffReq.URL.EscapedPath())

	b := mismatch.NewReport(mismatch.ProtocolHTTP, places.summary(request.Method, request.URL.EscapedPath())).
		WithDestination(dest).
		WithComparedDestinations(comparedDests).
		WithPhase(phase, candidateCount).
		WithClosest(closestMock.Name, fieldDiffs).
		WithPatternMisses(patternMisses(guarded)...).
		WithoutNoise(schemaTyped...).
		WithoutNoise(payloadHashPaths()...).
		// Whole-request renders for the CLI side-by-side diff. Mock.Noise is
		// passed so obfuscated values stay redacted on both sides.
		WithRenderedRequests(
			renderMockRequest(mockReq, closestMock.Noise),
			renderLiveRequest(request, liveBody, places),
		)
	if len(fieldDiffs) == 0 {
		// Nothing structurally differs vs the closest candidate, yet the
		// matcher rejected everything — point the user at the phase instead
		// of the misleading legacy "headers or body differ".
		b = b.WithDiff(fmt.Sprintf("closest mock %q has no field-level differences; match stopped at phase %q", closestMock.Name, phase))
	} else if allFieldDiffsAreClockTimeOnly(fieldDiffs, recordedTimestampOf(closestMock), integrations.AppClockNow(mockDb, time.Now())) {
		paths := make([]string, 0, len(fieldDiffs))
		for _, d := range fieldDiffs {
			if d.Path != "" {
				paths = append(paths, d.Path)
			}
		}
		b = b.WithNextSteps(fmt.Sprintf(
			"The recording holds this call and only its time moved (%s). Check the clock distance or declare the time field as noise in keploy.yml; no new recording is needed.",
			strings.Join(paths, ", "),
		))
	}
	r = b.Build()
	// The closest mock is on another route by the rule the lax matcher reads
	// a route by (SchemaMatch): another method, or a path MatchURLPath does
	// not take for the call's, url noise and id segments relaxed as the
	// match relaxed them (the proven switch relaxes no id segment).
	r.ClosestOnAnotherRoute = string(mockReq.Method) != request.Method ||
		!h.matchURLPathWithRawNoise(ctx, mockReq.URL, request.URL.Path, request.URL.EscapedPath(), urlNoise, closestMock.Noise, autoURLDynamic && !exact)
	if r != nil {
		r.FieldReasons = reasonsOf(guarded)
	}
	return withRoutePlacesFor(r, request, closestMock, comparedPool, variableTable(mockDb), places, exact), places
}

// allFieldDiffsAreClockTimeOnly reports whether every diff in fieldDiffs is a
// value-only change on a date/time/timestamp value (including a path whose
// only differing segments are date/time tokens).
func allFieldDiffsAreClockTimeOnly(fieldDiffs []models.MockFieldDiff, recAt, liveNow time.Time) bool {
	if len(fieldDiffs) == 0 {
		return false
	}
	for _, d := range fieldDiffs {
		if d.Kind != models.DiffKindValueChanged {
			return false
		}
		rec := strings.TrimSpace(unquoteStrictDiffVal(d.Expected))
		live := strings.TrimSpace(unquoteStrictDiffVal(d.Actual))
		if rec == "" || live == "" {
			return false
		}
		if d.Path == "path" {
			rSegs := strings.Split(rec, "/")
			lSegs := strings.Split(live, "/")
			if len(rSegs) != len(lSegs) {
				return false
			}
			anyDiff := false
			for i := range rSegs {
				if rSegs[i] == lSegs[i] {
					continue
				}
				anyDiff = true
				if !isClockDateOrTimePair(rSegs[i], recAt, lSegs[i], liveNow) {
					return false
				}
			}
			if !anyDiff {
				return false
			}
			continue
		}
		if !isClockDateOrTimePair(rec, recAt, live, liveNow) {
			return false
		}
	}
	return true
}

// matchesTypeKind reports whether a matcher type_changed diff side (either a
// bare container kind such as "object" or a scalar "<type>: <value>") has JSON
// type kind.
func matchesTypeKind(side, kind string) bool {
	return side == kind || strings.HasPrefix(side, kind+": ")
}

// patternRefusals are the fields of m's recorded request body that
// keploy.yml's request-body entry with patterns (userBodyNoise) guards and a
// side's value is outside of, each with its reason (matcher.PatternWhy), as
// the strict comparison reads them: a recorded value the obfuscator redacted
// is not held to the patterns, the live one is.
func patternRefusals(m *models.Mock, header http.Header, liveBody []byte, userBodyNoise map[string][]string) []strictField {
	k := strictKnown{n: strictNoise{body: matcher.NewNoiseLookup(userBodyNoise)}, values: util.NewNoiseChecker(m.Noise)}
	var out []strictField
	for _, f := range k.bodyDiffs(m.Spec.HTTPReq, &req{header: header, body: liveBody}) {
		if f.why != "" {
			out = append(out, f)
		}
	}
	return out
}

// comparedDestinations returns the upstream authority of every mock in the
// pool this report was built against, or nil when the "does anything here
// target the live upstream?" question cannot be answered from it — nil means
// undecidable, and an undecidable check leaves today's message exactly as it
// was (mismatch.WithComparedDestinations carries the full WHY).
//
// The claim it feeds is strictly LOCAL: "no mock in the compared set targets
// this host". It is deliberately NOT the stronger "this host was never
// recorded". That stronger claim needs global, consumption-immune knowledge
// of the whole test set, and keploy does not have it here: HTTP per-test
// mocks are consumed on match (updateMock -> DeleteFilteredMock) and the
// agent then strips every consumed mock from the pool it sends for all later
// tests (pkg/service/agent/agent.go filterOutDeleted over TotalConsumedMocks).
// Once a host's last mock has been served it is gone from every pool while
// having been recorded all along — so an absence read off any pool, however
// carefully assembled, eventually accuses the application's own upstream. The
// weaker claim costs a sentence of precision and is always true.
//
// nil (undecidable) when:
//   - the pool is empty — there is nothing to have compared against. In
//     production this is the diag-less path (a caller that supplied no
//     matchDiag) and the mockDb-read-failed path; on the schema-survivor path
//     the builder does NOT reload the pool, but matchDiag.pool carries the
//     compared set out of match() so that path is decidable too;
//   - the pool holds fewer mocks than the matcher reported comparing, so what
//     is in hand is a subset of the compared set and "none of them" would
//     overreach. matchDiag.pool never trips this (len(pool) == candidates by
//     construction); it fires for a caller that hands over a partial pool —
//     a test, or a future parser reusing this builder — and for the re-read
//     path if a concurrent consumption shrank the pool between the match and
//     the report. Kept as the defence for those callers, not as a live
//     production branch.
//   - any mock in it carries no readable destination — that mock could be the
//     one that targeted the live call, so the set proves nothing.
//
// This runs only on the miss path, where a report is already being rendered,
// so the walk never touches the matching hot path.
func comparedDestinations(pool []*models.Mock, candidateCount int) []string {
	if len(pool) == 0 || len(pool) < candidateCount {
		return nil
	}
	// Sized for distinct UPSTREAMS, not for mocks: a recorded test set has
	// single-digit distinct hosts behind hundreds of mocks, so len(pool)
	// would over-allocate by two orders of magnitude on every miss.
	const typicalDistinctHosts = 8
	seen := make(map[string]struct{}, typicalDistinctHosts)
	dests := make([]string, 0, typicalDistinctHosts)
	for _, mock := range pool {
		dest, ok := mock.RecordedDestination()
		if !ok {
			return nil
		}
		if _, dup := seen[dest]; dup {
			continue
		}
		seen[dest] = struct{}{}
		dests = append(dests, dest)
	}
	return dests
}

// pickClosestCandidate prefers a schema-match survivor (already same
// method/path/keys) and falls back to the lowest-Levenshtein "METHOD path"
// candidate across the pool, same-method candidates first. A call that
// carries an operation (liveOp, its models.HTTPOperationLabel) is diffed
// against a recording of the same operation where there is one: the first
// survivor of it, else the first survivor; in the pool, each key is named
// with its operation (models.WithHTTPOperation), so one of the same
// operation is nearer. A recording's operation and key are read once
// (recordedOperations, recordedRoutes).
func pickClosestCandidate(request *http.Request, liveOp string, schemaSurvivors, pool []*models.Mock) *models.Mock {
	var survivor *models.Mock
	for _, m := range schemaSurvivors {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if liveOp == "" || recordedOperations.of(m.Spec.HTTPReq) == liveOp {
			return m
		}
		if survivor == nil {
			survivor = m
		}
	}
	if survivor != nil {
		return survivor
	}
	actualKey := models.WithHTTPOperation(request.Method+" "+request.URL.Path, liveOp)
	bestDist := -1
	var closest *models.Mock
	for pass := 0; pass < 2; pass++ {
		for _, mock := range pool {
			if mock == nil || mock.Spec.HTTPReq == nil {
				continue
			}
			if pass == 0 && string(mock.Spec.HTTPReq.Method) != request.Method {
				continue
			}
			dist := levenshtein.ComputeDistance(actualKey, recordedRoutes.of(mock.Spec.HTTPReq))
			if bestDist < 0 || dist < bestDist {
				bestDist = dist
				closest = mock
			}
			if bestDist == 0 {
				// No later recording is nearer: the first of the call's
				// own route is the closest.
				break
			}
		}
		if closest != nil {
			break
		}
	}
	return closest
}

// The former isTelemetryEgress / telemetryEgressPaths legacy bypass ({/v1/traces,
// /ingest} POST) was removed: both paths are built-in telemetry defaults now, so
// models.ResolvePassThrough handles them — and, unlike the legacy check, it
// honours a user mode:"off" override instead of unconditionally re-skipping.

// mockNamesOf is the names of mocks, in order, for a debug entry.
func mockNamesOf(mocks []*models.Mock) []string {
	names := make([]string, len(mocks))
	for i, m := range mocks {
		names[i] = m.Name
	}
	return names
}

func httpSchemaMatchedAllUnmarked(mocks []*models.Mock) bool {
	if len(mocks) == 0 {
		return true
	}
	for _, m := range mocks {
		if m == nil {
			continue
		}
		if len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m) || hasVariables(m) {
			return false
		}
	}
	return true
}
