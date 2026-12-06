package http

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// refusedExpectBodyFraming describes the request body framing of an
// Expect: 100-continue request whose server answered without reading the body
// (final status >= 300 refusal, or an answer-before-body 2xx that ended before
// any client body byte arrived). Some clients (such as Apache HttpClient 5)
// still transmit the request body or terminating chunk even when the refusal
// carries Connection: close, so the parser drains any trailing refused body
// bytes before reading EOF or the next request.
type refusedExpectBodyFraming struct {
	contentLength int
	chunked       bool
}

func parseRefusedExpectBodyFraming(reqHead []byte) (refusedExpectBodyFraming, bool) {
	head, _, _, ok := messageHead(reqHead, false)
	if !ok {
		return refusedExpectBodyFraming{}, false
	}
	cl, chunked, err := parseHeaders(head, false)
	if err != nil {
		return refusedExpectBodyFraming{}, false
	}
	if !chunked && cl <= 0 {
		return refusedExpectBodyFraming{}, false
	}
	return refusedExpectBodyFraming{contentLength: cl, chunked: chunked}, true
}

// standardHTTPMethodPrefixes are standard HTTP/1.1 & WebDAV request methods
// followed by a single space. Used to distinguish a new request line on a
// keep-alive connection from a refused request's body bytes (which can consist
// purely of HTTP token characters followed immediately by the next request,
// e.g. "0123456789abcdefGET /next HTTP/1.1\r\n").
var standardHTTPMethodPrefixes = [][]byte{
	[]byte("GET "),
	[]byte("HEAD "),
	[]byte("POST "),
	[]byte("PUT "),
	[]byte("DELETE "),
	[]byte("CONNECT "),
	[]byte("OPTIONS "),
	[]byte("TRACE "),
	[]byte("PATCH "),
	[]byte("PROPFIND "),
	[]byte("PROPPATCH "),
	[]byte("MKCOL "),
	[]byte("COPY "),
	[]byte("MOVE "),
	[]byte("LOCK "),
	[]byte("UNLOCK "),
	[]byte("REPORT "),
	[]byte("MKCALENDAR "),
	[]byte("SEARCH "),
	[]byte("PRI "),
}

// looksLikeNewHTTPRequestPrefix classifies leading client bytes after a
// keep-alive Expect: 100-continue refusal:
//   - matched=true, needMore=false: starts with a valid HTTP request line for
//     a standard method (the client skipped the body and sent the next request).
//   - matched=false, needMore=false: cannot be a standard HTTP request line
//     (the client sent the refused request's body, e.g. Content-Length bytes
//     or a chunked terminator "0\r\n\r\n").
//   - matched=false, needMore=true: prefix of a standard request line, need
//     more bytes up to '\n' to decide.
func looksLikeNewHTTPRequestPrefix(b []byte) (matched bool, needMore bool) {
	b = b[emptyLinesBefore(b):]
	if len(b) == 0 {
		return false, true
	}
	var methodMatched, prefixOfMethod bool
	var prefLen int
	for _, pref := range standardHTTPMethodPrefixes {
		if len(b) >= len(pref) {
			if bytes.Equal(b[:len(pref)], pref) {
				methodMatched = true
				prefLen = len(pref)
				break
			}
		} else if bytes.Equal(pref[:len(b)], b) {
			prefixOfMethod = true
		}
	}
	if !methodMatched {
		return false, prefixOfMethod
	}
	nl := bytes.IndexByte(b, '\n')
	if nl >= 0 {
		_, _, _, ok := startLine(b[:nl+1], false)
		return ok, false
	}
	if len(b) > 8192 {
		return false, false
	}
	// Validate the partial request line after "<METHOD> " so body bytes that
	// merely begin with a method prefix fail fast without waiting for '\n'.
	rest := b[prefLen:]
	sp := bytes.IndexByte(rest, ' ')
	if sp == 0 {
		return false, false
	}
	target := rest
	if sp > 0 {
		target = rest[:sp]
	}
	for _, c := range target {
		if c <= 0x20 || c >= 0x7f {
			return false, false
		}
	}
	if sp > 0 {
		ver := rest[sp+1:]
		const http1 = "HTTP/1."
		if len(ver) <= len(http1) {
			if !bytes.Equal(ver, []byte(http1[:len(ver)])) {
				return false, false
			}
		} else {
			if !bytes.Equal(ver[:len(http1)], []byte(http1)) {
				return false, false
			}
			tail := ver[len(http1):]
			if len(tail) > 2 || tail[0] < '0' || tail[0] > '9' {
				return false, false
			}
			if len(tail) == 2 && tail[1] != '\r' {
				return false, false
			}
		}
	}
	return false, true
}

// drainPendingRefusedBodyV2 runs at the start of the next recordV2 loop
// iteration after a keep-alive Expect: 100-continue refusal. If the client
// sent its refused body anyway (Apache HttpClient 5 terminateRequest,
// curl --keep-sending-on-error), it consumes and discards exactly that framed
// body from stream while leaving the subsequent request intact on stream.
// If the client skipped the body and sent a new request directly, it leaves
// the new request untouched (returning any partial first-line bytes read in
// carry, never crossing the header section boundary).
func drainPendingRefusedBodyV2(stream *fakeconn.FakeConn, f refusedExpectBodyFraming) (carry []byte, firstChunk fakeconn.Chunk, hasFirst bool, err error) {
	c, perr := stream.Peek()
	if perr != nil {
		return nil, fakeconn.Chunk{}, false, perr
	}
	matched, needMore := looksLikeNewHTTPRequestPrefix(c.Bytes)
	if matched {
		return nil, fakeconn.Chunk{}, false, nil
	}
	var probe []byte
	var overflowChunk fakeconn.Chunk
	var hasOverflowChunk bool
	if needMore {
		firstChunk = c
		hasNonEmptyFirst := emptyLinesBefore(c.Bytes) < len(c.Bytes)
		for needMore {
			pc, err := stream.Peek()
			if err != nil {
				return nil, fakeconn.Chunk{}, false, err
			}
			if !hasNonEmptyFirst && emptyLinesBefore(pc.Bytes) < len(pc.Bytes) {
				firstChunk = pc
				hasNonEmptyFirst = true
			}
			take := len(pc.Bytes)
			if nl := bytes.IndexByte(pc.Bytes, '\n'); nl >= 0 && nl+1 < take {
				take = nl + 1
			}
			prevLen := len(probe)
			buf := make([]byte, take)
			n, rerr := stream.Read(buf)
			if n > 0 {
				probe = append(probe, buf[:n]...)
				if !f.chunked && f.contentLength > 0 && prevLen <= f.contentLength && len(probe) > f.contentLength && !hasOverflowChunk {
					overflowChunk = pc
					hasOverflowChunk = true
				}
			}
			if rerr != nil {
				return nil, fakeconn.Chunk{}, false, rerr
			}
			matched, needMore = looksLikeNewHTTPRequestPrefix(probe)
		}
		if matched {
			return probe, firstChunk, true, nil
		}
	}

	// Client transmitted the refused request's body: consume and discard the
	// exact framed body bytes without consuming any byte of the next request.
	if !f.chunked && f.contentLength > 0 {
		if len(probe) > f.contentLength {
			fc := firstChunk
			if hasOverflowChunk {
				fc = overflowChunk
			}
			return probe[f.contentLength:], fc, true, nil
		}
		rem := f.contentLength - len(probe)
		var scratch [32 * 1024]byte
		for rem > 0 {
			want := rem
			if want > len(scratch) {
				want = len(scratch)
			}
			n, rerr := stream.Read(scratch[:want])
			rem -= n
			if rerr != nil {
				return nil, fakeconn.Chunk{}, false, rerr
			}
		}
		return nil, fakeconn.Chunk{}, false, nil
	}

	// Chunked refused body (e.g. HttpCore5 sending "0\r\n\r\n").
	var cb chunkedBody
	buf := append([]byte(nil), probe...)
	if len(buf) > 0 {
		done, cerr := cb.feed(buf)
		if cerr != nil {
			return nil, fakeconn.Chunk{}, false, cerr
		}
		if done {
			if cb.end < len(buf) {
				return buf[cb.end:], firstChunk, true, nil
			}
			return nil, fakeconn.Chunk{}, false, nil
		}
	}
	for {
		pc, err := stream.Peek()
		if err != nil {
			return nil, fakeconn.Chunk{}, false, err
		}
		prevLen := len(buf)
		buf = append(buf, pc.Bytes...)
		done, cerr := cb.feed(buf)
		if cerr != nil {
			return nil, fakeconn.Chunk{}, false, cerr
		}
		take := len(pc.Bytes)
		if done {
			take = cb.end - prevLen
		}
		if take > 0 {
			if take == len(pc.Bytes) {
				_, _ = stream.ReadChunk()
			} else {
				_, _ = stream.Read(make([]byte, take))
			}
		}
		if done {
			return nil, fakeconn.Chunk{}, false, nil
		}
	}
}

// nextRequestAfterRefusal reads the start of the client's next request after
// decodeHTTP served a keep-alive Expect: 100-continue refusal. If the client
// sends the refused request's body (Content-Length or chunked, e.g. Apache
// HttpClient 5 terminateRequest or curl --keep-sending-on-error), it drains
// and discards exactly that framed body while preserving any following request
// bytes read in the same packet.
func nextRequestAfterRefusal(ctx context.Context, logger *zap.Logger, clientConn net.Conn, refusedHead []byte) ([]byte, error) {
	f, ok := parseRefusedExpectBodyFraming(refusedHead)
	if !ok {
		return nextRequest(ctx, logger, clientConn, nil)
	}
	// Read raw bytes before stripping any leading CR/LF so a post-refusal
	// Content-Length body beginning with '\r' or '\n' is counted in full.
	var buf []byte
	for len(buf) == 0 {
		more, rerr := pUtil.ReadBytesWaiting(ctx, logger, clientConn)
		if len(more) > 0 {
			buf = append(buf, more...)
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	matched, needMore := looksLikeNewHTTPRequestPrefix(buf)
	for needMore {
		more, rerr := pUtil.ReadBytesWaiting(ctx, logger, clientConn)
		if len(more) > 0 {
			buf = append(buf, more...)
			matched, needMore = looksLikeNewHTTPRequestPrefix(buf)
		}
		if rerr != nil {
			if matched {
				return nextRequest(ctx, logger, clientConn, buf)
			}
			return nil, rerr
		}
	}
	if matched {
		return nextRequest(ctx, logger, clientConn, buf)
	}

	var rest []byte
	if !f.chunked && f.contentLength > 0 {
		if len(buf) >= f.contentLength {
			rest = bytes.Clone(buf[f.contentLength:])
		} else {
			rem := f.contentLength - len(buf)
			for rem > 0 {
				more, rerr := pUtil.ReadBytesWaiting(ctx, logger, clientConn)
				if len(more) > 0 {
					if len(more) >= rem {
						rest = bytes.Clone(more[rem:])
						break
					}
					rem -= len(more)
				}
				if rerr != nil {
					return nil, rerr
				}
			}
		}
		return nextRequest(ctx, logger, clientConn, rest)
	}

	// Chunked refused body.
	var cb chunkedBody
	done, cerr := cb.feed(buf)
	if cerr != nil {
		return nil, cerr
	}
	for !done {
		more, rerr := pUtil.ReadBytesWaiting(ctx, logger, clientConn)
		if len(more) > 0 {
			buf = append(buf, more...)
			done, cerr = cb.feed(buf)
			if cerr != nil {
				return nil, cerr
			}
		}
		if rerr != nil && !done {
			return nil, rerr
		}
	}
	if cb.end < len(buf) {
		rest = bytes.Clone(buf[cb.end:])
	}
	return nextRequest(ctx, logger, clientConn, rest)
}

// beforeClaimHookKey installs a predicate consulted by claim() right before
// consuming a mock. Used during the pre-100-continue refusal probe so a
// refused candidate is never consumed if an earlier unconsumed accepted
// candidate matches the same request head and framing.
type beforeClaimHookKey struct{}

var errClaimPreempted = errors.New("expect-continue refusal preempted by earlier accepted candidate")

func withBeforeClaimHook(ctx context.Context, fn func(*models.Mock) bool) context.Context {
	return context.WithValue(ctx, beforeClaimHookKey{}, fn)
}

func beforeClaimHook(ctx context.Context) func(*models.Mock) bool {
	fn, _ := ctx.Value(beforeClaimHookKey{}).(func(*models.Mock) bool)
	return fn
}

// precedesInReplayOrder reports whether candidate a comes strictly before b
// under HTTP replay ordering: open test's own mocks before unowned, per-test
// mocks before session mocks, and earlier recorded timestamp/number first.
func precedesInReplayOrder(a, b *models.Mock, own func(*models.Mock) bool) bool {
	if own != nil {
		oa, ob := own(a), own(b)
		if oa != ob {
			return oa
		}
	}
	if a.TestModeInfo.Lifetime != b.TestModeInfo.Lifetime {
		return a.TestModeInfo.Lifetime == models.LifetimePerTest
	}
	return recordedBefore(a, b)
}

// nonNoiseHeaderMismatches counts non-noise request header differences between
// live and rec so an earlier accepted mock with a different non-noise header
// (e.g. X-Key: a vs X-Key: b) does not preempt a closer refused mock.
func nonNoiseHeaderMismatches(live http.Header, rec map[string]string, headerNoise map[string][]string) int {
	isNoisy := func(k string) bool {
		lk := strings.ToLower(k)
		switch lk {
		case "host", "content-length", "transfer-encoding", "expect", "connection", "accept-encoding", "user-agent":
			return true
		}
		if strings.HasPrefix(lk, "keploy") {
			return true
		}
		for nk, pats := range headerNoise {
			if len(pats) == 0 && strings.EqualFold(nk, k) {
				return true
			}
		}
		return false
	}
	recNorm := make(map[string]string, len(rec))
	for k, v := range rec {
		if isNoisy(k) {
			continue
		}
		recNorm[strings.ToLower(k)] = v
	}
	liveNorm := make(map[string]string, len(live))
	for k, vs := range live {
		if isNoisy(k) {
			continue
		}
		liveNorm[strings.ToLower(k)] = strings.Join(vs, ",")
	}
	mismatches := 0
	for k, rv := range recNorm {
		if lv, ok := liveNorm[k]; !ok || lv != rv {
			mismatches++
		}
	}
	for k := range liveNorm {
		if _, ok := recNorm[k]; !ok {
			mismatches++
		}
	}
	return mismatches
}

// hasEarlierAcceptedExpectCandidate reports whether pool (or bounded off-heap
// HTTP chunks when Pass-2 windowing is active) contains any unconsumed
// non-refused HTTP mock that matches input's head and framing and precedes
// pickedRef in replay order. When true, decodeHTTP must write
// "HTTP/1.1 100 Continue" and read the body rather than serving pickedRef out
// of order.
func (h *HTTP) hasEarlierAcceptedExpectCandidate(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	pool []*models.Mock,
	pickedRef *models.Mock,
	own func(*models.Mock) bool,
	headerNoise map[string][]string,
	urlNoise []string,
	strict strictNoise,
	useStrict bool,
) bool {
	if pickedRef == nil {
		return false
	}
	var hits map[string]uint64
	if mockDb != nil {
		hits = mockDb.SessionMockHitCounts()
	}
	refHits := hits[pickedRef.Name]
	var live destination
	var refMismatches int
	if useStrict {
		live = liveDestination(ctx, input)
	} else if pickedRef.Spec.HTTPReq != nil {
		refMismatches = nonNoiseHeaderMismatches(input.header, pickedRef.Spec.HTTPReq.Header, headerNoise)
	}
	if len(pool) > 0 && h.hasEarlierAcceptedInSlice(ctx, mockDb, input, pool, pickedRef, hits, refHits, live, refMismatches, own, headerNoise, urlNoise, strict, useStrict) {
		return true
	}
	if mockDb == nil || !integrations.WindowKindActive(mockDb, models.HTTP) {
		return false
	}
	return h.hasEarlierAcceptedOffHeapExpectCandidate(ctx, mockDb, input, pickedRef, hits, refHits, live, refMismatches, own, headerNoise, urlNoise, strict, useStrict)
}

func (h *HTTP) hasEarlierAcceptedInSlice(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	slice []*models.Mock,
	pickedRef *models.Mock,
	hits map[string]uint64,
	refHits uint64,
	live destination,
	refMismatches int,
	own func(*models.Mock) bool,
	headerNoise map[string][]string,
	urlNoise []string,
	strict strictNoise,
	useStrict bool,
) bool {
	var earlier []*models.Mock
	for _, m := range slice {
		if m == nil || m.Kind != models.Kind(models.HTTP) || m.Spec.HTTPReq == nil {
			continue
		}
		if isOpenAtStop(m) || isExpectContinueRefused(m) {
			continue
		}
		if !precedesInReplayOrder(m, pickedRef, own) {
			continue
		}
		if len(hits) > 0 && hits[m.Name] > refHits {
			continue
		}
		if !sameExpectContinueFraming(input, m, headerNoise) {
			continue
		}
		earlier = append(earlier, m)
	}
	if mockDb != nil {
		earlier = integrations.WithoutKept(mockDb, earlier)
	}
	if len(earlier) == 0 {
		return false
	}
	if useStrict {
		for _, acc := range earlier {
			if len(strictHeadDiff(ctx, input, live, acc, strict)) == 0 {
				return true
			}
		}
		return false
	}
	schemaMatched, err := h.SchemaMatch(ctx, input, earlier, headerNoise, urlNoise, false)
	if err != nil || len(schemaMatched) == 0 {
		return false
	}
	for _, acc := range schemaMatched {
		if nonNoiseHeaderMismatches(input.header, acc.Spec.HTTPReq.Header, headerNoise) <= refMismatches {
			return true
		}
	}
	return false
}

// hasEarlierAcceptedOffHeapExpectCandidate streams off-heap HTTP mocks in
// bounded chunks (without pinning models.HTTP resident) to detect any earlier
// accepted Expect: 100-continue upload when a deferred giant exact cohort or
// active env rewrites keep matching candidates off-heap.
func (h *HTTP) hasEarlierAcceptedOffHeapExpectCandidate(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	pickedRef *models.Mock,
	hits map[string]uint64,
	refHits uint64,
	live destination,
	refMismatches int,
	own func(*models.Mock) bool,
	headerNoise map[string][]string,
	urlNoise []string,
	strict strictNoise,
	useStrict bool,
) bool {
	found := false
	visit := func(raw []*models.Mock) bool {
		ch := integrations.WithoutSpent(mockDb, raw)
		if len(ch) == 0 {
			return true
		}
		if h.hasEarlierAcceptedInSlice(ctx, mockDb, input, ch, pickedRef, hits, refHits, live, refMismatches, own, headerNoise, urlNoise, strict, useStrict) {
			found = true
			return false
		}
		return true
	}
	if envrewrite.Active(ctx) {
		_ = integrations.StreamWindowOffHeapKindByReqTime(mockDb, models.HTTP, 2048, visit)
		return found
	}
	if input == nil || input.url == nil {
		return false
	}
	exactKey := httpWindowExactKey(input.method, input.url.Path)
	if !integrations.HasDeferredGiantCohort(mockDb, models.HTTP, exactKey) {
		return false
	}
	_ = integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, []string{exactKey}, 2048, visit)
	return found
}

// withRefusedExpectOrderHook attaches the pre-claim ordering hook for an
// Expect: 100-continue refused-only probe. Kept as a separate method so
// matchCascade and its inner closures never capture mutable locals (avoiding
// heap escapes on the hot path when expectContinueRefusedOnly is false).
func (h *HTTP) withRefusedExpectOrderHook(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	headerNoise map[string][]string,
	urlNoise []string,
	strict strictNoise,
	useStrict bool,
) context.Context {
	return withBeforeClaimHook(ctx, func(picked *models.Mock) bool {
		return !h.hasEarlierAcceptedExpectCandidate(ctx, mockDb, input, pool, picked, own, headerNoise, urlNoise, strict, useStrict)
	})
}
