package http

import (
	"context"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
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

// strictBinaryBodyFitsIndexed runs ONLY after the strict pass (and JSON
// array-order unique-fit pass) finds zero fits. A binary body is defined as a
// binary media type or non-UTF-8 byte sequence: valid UTF-8 text stays strictly
// compared. Candidates matching method, path, query, media type, request-meaning
// headers, clocks, and non-binary multipart parts are returned in recorded order.
func strictBinaryBodyFitsIndexed(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, dynIx *dynamicPoolBucketIndex) ([]*models.Mock, error) {
	return strictBinaryBodyFitsWithMeta(ctx, input, live, pool, own, mockDb, n, dynIx, nil, "")
}

func strictBinaryBodyFitsWithMeta(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, dynIx, metaIx *dynamicPoolBucketIndex, metaPK string) ([]*models.Mock, error) {
	if input == nil || len(input.body) == 0 {
		return nil, nil
	}
	if dynIx != nil && !dynIx.hasBinaryBody {
		return nil, nil
	}
	if metaIx != nil && !metaIx.hasBinaryBody {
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
		cursorStamp := effectiveCursorStamp(mockDb, testStamp)
		cursorKey := "bin:" + pk
		start := dynIx.getCursor(cursorStamp, cursorKey)
		if start > len(bucket) {
			start = len(bucket)
		}
		if start > 0 && hasCursor && bucket[0] != nil &&
			bucket[0].TestModeInfo.Consume == models.ConsumeCursorSaturate &&
			cs.MockCursorIndex(servedKeyFor(bucket[0], own == nil || own(bucket[0])), 2) == 0 {
			start = 0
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
				if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) || !allowHTTPOutsideRecordingChangedValue(mockDb, input, m) {
					continue
				}
				isOwn := own == nil || own(m)
				if hasCursor && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
					if offset+i == start && len(out) == 0 {
						start = offset + i + 1
						dynIx.advanceCursor(cursorStamp, cursorKey, start)
					}
					continue
				}
				if strictBinaryBodyMatchesMock(ctx, input, live, m, n, liveIsMultipart) {
					out = append(out, m)
					ownerOK := isOwn || dynIx.bucketHasNoOwned(pk, own, baseStoreOf(ctx, mockDb))
					if ownerOK && offset+i == start &&
						(m.TestModeInfo.Lifetime == models.LifetimePerTest || integrations.StartupCutoffOf(mockDb).IsZero()) &&
						sameDestination(live, recordedDestination(m)) &&
						singleFitNoDynamicHeaderRankWorkForMock(input.header, m, n) {
						cls, _, _ := classifyLoginForMock(input, m, n)
						if cls == loginSameKnown {
							dynIx.advanceCursor(cursorStamp, cursorKey, start+1)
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
				if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) || !allowHTTPOutsideRecordingChangedValue(mockDb, input, m) {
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

	for i, m := range pool {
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
		if skipLaterPauseConcurrentHTTPWrite(mockDb, input, m) {
			continue
		}
		cand := sieve.mayBe(m)
		if !cand && hasEnv {
			cand = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if !cand {
			continue
		}
		if strictBinaryBodyMatchesMock(ctx, input, live, m, n, liveIsMultipart) {
			fits = append(fits, m)
			isOwn := own == nil || own(m)
			ownerOK := isOwn || (metaIx != nil && metaPK != "" && len(metaIx.wildBucket(input.method)) == 0 && metaIx.bucketHasNoOwned(metaPK, own, baseStoreOf(ctx, mockDb)))
			cursorOK := m.TestModeInfo.Consume != models.ConsumeCursorSaturate
			if !cursorOK && metaIx != nil && i == 0 {
				if cs, hasCursor := mockDb.(integrations.MockCursor); hasCursor {
					cursorOK = cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) == 0
				} else {
					cursorOK = !integrations.ExactServing(mockDb) && m.TestModeInfo.Lifetime == models.LifetimePerTest
				}
			}
			if (len(pool) > 16 || metaIx != nil) && !hasEnv && len(fits) == 1 && ownerOK && cursorOK &&
				(m.TestModeInfo.Lifetime == models.LifetimePerTest || integrations.StartupCutoffOf(mockDb).IsZero()) &&
				sameDestination(live, recordedDestination(m)) && singleFitNoDynamicHeaderRankWorkForMock(input.header, m, n) {
				if cls, _, _ := classifyLoginForMock(input, m, n); cls == loginSameKnown {
					return fits, nil
				}
			}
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
	fits = filterHTTPMayServeCandidates(ctx, mockDb, input, fits, fits)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	fits, outsidePins := filterOutsideToInsideClockFitsWithPins(ctx, input, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, _, _ = h.filterLoginWallFits(ctx, input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}
	liveIsMultipart := isMultipartMediaType(mediaTypeKey(input.header.Get("Content-Type")))
	member := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if strictFitsMock(ctx, input, live, m, n) {
			return true
		}
		return strictBinaryBodyMatchesMock(ctx, input, live, m, n, liveIsMultipart) &&
			httpFinalMayServe(ctx, mockDb, input, m, nil)
	}
	picked, commit, answered := h.strictCursorPickURL(fits, own, mockDb, statefulMocks, n.url, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == "GET" || input.method == "HEAD") && !mockHasDifferingLoginHeader(input, picked, n) {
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
	commitOutsideClockPinForServed(mockDb, outsidePins, picked)
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	h.emitBinaryBodyNoticeOnce(mockDb, input, served)
	return served, nil, false, nil
}

func (h *HTTP) emitBinaryBodyNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock) {
	mockName := ""
	if served != nil {
		mockName = served.Name
	}
	integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindUncomparedPayload,
		MockName: mockName,
		Field:    "body",
		Reason:   integrations.UncertainReasonUncomparedPayload,
	})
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
