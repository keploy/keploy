package http

import (
	"context"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// isBinaryMediaType reports whether mt is an explicitly binary wire format
// (such as protobuf, PDF, archive, or raster/media bytes) whose payloads must
// be treated as binary even when a particular payload happens to consist only
// of valid UTF-8 bytes. Plain text under generic application/octet-stream is
// routed to text comparison via dynamicval rather than blind binary matching.
func isBinaryMediaType(mt string) bool {
	switch mt {
	case "application/x-protobuf", "application/protobuf", "application/proto",
		"application/vnd.google.protobuf", "application/grpc", "application/grpc+proto", "application/grpc-web",
		"application/pdf", "application/zip", "application/x-zip-compressed",
		"application/gzip", "application/x-gzip":
		return true
	}
	if strings.HasSuffix(mt, "+protobuf") || strings.HasSuffix(mt, "+proto") {
		return true
	}
	if strings.HasPrefix(mt, "image/") && mt != "image/svg+xml" {
		return true
	}
	return strings.HasPrefix(mt, "audio/") || strings.HasPrefix(mt, "video/")
}

// isBinaryBody reports whether body with lowercased media type mt is treated
// as a binary payload (non-UTF-8 bytes or an explicitly binary media type such
// as protobuf). Plain UTF-8 text/JSON bodies stay strictly compared.
func isBinaryBody(mt string, body []byte) bool {
	if len(body) == 0 {
		return false
	}
	return isBinaryMediaType(mt) || !utf8.Valid(body)
}

// strictBinaryBodyFits runs ONLY after the strict pass (and JSON array-order
// unique-fit pass) finds zero fits. A binary body is defined strictly as a
// non-UTF-8 byte sequence (!utf8.Valid): valid UTF-8 text stays strictly
// compared.
//
// For a binary request body (or a multipart/* body containing a binary part),
// candidates matching method, path, query, media type, request-meaning
// headers, clocks, and all non-binary multipart parts are returned in pool
// order so equal binary bodies always win first (in the strict pass) and
// differing binary bodies (such as ZIP archives with fresh timestamps) are
// served in recorded order with one per-set notice ("binary body differs, not
// compared").
// strictBinaryBodyFitsIndexed runs ONLY after the strict pass (and JSON
// array-order pass) found zero fits. It handles opaque binary request bodies
// (and multipart bodies containing an opaque binary part) on an exact route
// without mutating or relaxing non-binary text/JSON matching.
func strictBinaryBodyFitsIndexed(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, dynIx *dynamicPoolBucketIndex) ([]*models.Mock, error) {
	if input == nil || len(input.body) == 0 {
		return nil, nil
	}
	if dynIx != nil && !dynIx.hasBinaryBody {
		return nil, nil
	}
	liveCT := input.header.Get("Content-Type")
	liveMT := mediaTypeKey(liveCT)
	liveIsMultipart := isMultipartMediaType(liveMT)
	liveIsBinary := isBinaryBody(liveMT, input.body)
	if !liveIsBinary && !liveIsMultipart {
		return nil, nil
	}
	if liveIsMultipart && !multipartHasBinaryPart(liveCT, input.body) {
		return nil, nil
	}

	sieve := newStrictSieve(input, n)
	hasEnv := envrewrite.Active(ctx)
	if dynIx != nil && len(pool) > 16 && !hasEnv && input.url != nil && len(dynIx.wildBucket(input.method)) == 0 {
		pk, bucket := dynIx.exactPathBucket(input.method, input.url.Path, n)
		if len(bucket) == 0 {
			return nil, nil
		}
		cs, hasCursor := mockDb.(integrations.MockCursor)
		_, testStamp, _ := dynamicValBindingsFor(mockDb)
		cursorKey := "bin:" + pk
		start := dynIx.getCursor(testStamp, cursorKey)
		if start > len(bucket) {
			start = len(bucket)
		}
		scanSlice := func(sl []*models.Mock, offset int) ([]*models.Mock, error) {
			var out []*models.Mock
			for i, m := range sl {
				if i&63 == 0 && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				isOwn := own == nil || own(m)
				if hasCursor && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
					if offset+i == start && len(out) == 0 {
						start = offset + i + 1
						dynIx.advanceCursor(testStamp, cursorKey, start)
					}
					continue
				}
				if strictBinaryBodyMatchesMock(ctx, input, live, m, n, liveIsMultipart) {
					out = append(out, m)
					if isOwn && offset+i == start && sameDestination(live, recordedDestination(m)) && singleFitNoHeaderRankWork(input.header, m.Spec.HTTPReq.Header, n) {
						cls, _, _ := classifyLoginForMock(input, m, n)
						if cls == loginSameKnown {
							dynIx.advanceCursor(testStamp, cursorKey, start+1)
							return out, nil
						}
					}
				}
			}
			return out, nil
		}
		if fits, err := scanSlice(bucket[start:], start); err != nil || len(fits) > 0 {
			return fits, err
		}
		if start > 0 {
			var fallback []*models.Mock
			for _, m := range bucket[:start] {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if strictBinaryBodyMatchesMock(ctx, input, live, m, n, liveIsMultipart) {
					fallback = append(fallback, m)
				}
			}
			return fallback, nil
		}
		return nil, nil
	}

	seen := make(map[*models.Mock]struct{}, len(pool))
	var fits []*models.Mock

	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		cand := sieve.mayBe(m)
		if !cand && hasEnv {
			cand = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if !cand {
			continue
		}
		if strictBinaryBodyMatchesMock(ctx, input, live, m, n, liveIsMultipart) {
			fits = append(fits, m)
		}
	}
	return fits, nil
}

func multipartHasBinaryPart(ct string, body []byte) bool {
	return multipartHasBinaryPartDepth(ct, body, 0)
}

func multipartHasBinaryPartDepth(ct string, body []byte, depth int) bool {
	if depth > maxMultipartDepth {
		return false
	}
	parts, ok := multipartParts(ct, body)
	if !ok {
		return false
	}
	for _, p := range parts {
		if isBinaryBody(p.mediaType, p.data) {
			return true
		}
		if isMultipartMediaType(p.mediaType) && multipartHasBinaryPartDepth(p.rawCT, p.data, depth+1) {
			return true
		}
	}
	return false
}

func strictBinaryBodyMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, liveIsMultipart bool) bool {
	r := m.Spec.HTTPReq
	if r == nil {
		return false
	}
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	recCT := headerValue(r.Header, "Content-Type")
	recMT := mediaTypeKey(recCT)
	if liveIsMultipart {
		if !isMultipartMediaType(recMT) {
			return false
		}
		if len(k.multipartDiffsAllowBinaryPart(recCT, string(recordedBody(r)), input.header.Get("Content-Type"), input.body)) > 0 {
			return false
		}
		return len(k.clockDiffs(ctx, input, m)) == 0
	}
	if isMultipartMediaType(recMT) {
		return false
	}
	rec := recordedBody(r)
	if !isBinaryBody(recMT, rec) {
		return false
	}
	return len(k.clockDiffs(ctx, input, m)) == 0
}

// strictServeBinaryBodyFits ranks binary-body fallback candidates via the
// shared header rule (open test first -> equal headers -> paired login
// preference -> recorded order), claims the winner, and emits at most one
// per-set Info notice: "binary body differs, not compared".
func (h *HTTP) strictServeBinaryBodyFits(ctx context.Context, input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	liveIsMultipart := isMultipartMediaType(mediaTypeKey(input.header.Get("Content-Type")))
	member := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if strictFitsMock(ctx, input, live, m, n) {
			return true
		}
		return strictBinaryBodyMatchesMock(ctx, input, live, m, n, liveIsMultipart)
	}
	picked, commit, answered := h.strictCursorPickURL(fits, own, mockDb, statefulMocks, n.url, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() && (input.method == "GET" || input.method == "HEAD") {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb, nil, nil)
	if err != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, err
	}
	if !claimed {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, true, nil
	}
	if n.absent != nil {
		if absentOK := n.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, n.header, n.headerPats, absentOK); len(keys) > 0 {
				n.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if n.absentNames != nil {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			n.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
		}
	}
	if commit != nil {
		commit()
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	h.emitBinaryBodyNoticeOnce(mockDb, input)
	return served, nil, false, nil
}

func (h *HTTP) emitBinaryBodyNoticeOnce(mockDb integrations.MockMemDb, input *req) {
	if h.Logger == nil {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	if pairs == nil {
		return
	}
	shape := ""
	if input != nil {
		shape = input.method
		if input.url != nil {
			shape += " " + input.url.Path
		}
	}
	if pairs.EmitNoticeOnce("binary:" + shape) {
		h.Logger.Info("binary body differs, not compared")
	}
}
