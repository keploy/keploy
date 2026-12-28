package http

import (
	"context"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	piiMetadataKey       = "keployPII"
	piiFieldsMetadataKey = "keployPIIFields"
)

// mockMadeWithPIIMasking reports whether m was recorded with PII masking
// enabled (using the PII-only metadata keys; never triggered by secret
// redaction alone).
func mockMadeWithPIIMasking(m *models.Mock) bool {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return false
	}
	return strings.HasPrefix(m.Spec.Metadata[piiMetadataKey], "v1:") ||
		strings.TrimSpace(m.Spec.Metadata[piiFieldsMetadataKey]) != ""
}

func anyMockMayHaveMaskedURL(pool []*models.Mock) bool {
	for _, m := range pool {
		if mockMayHaveMaskedURL(m) {
			return true
		}
	}
	return false
}

// mockMayHaveMaskedURL reports whether m was recorded with PII masking that
// may have altered its URL path or query. Real recorder labels use the form
// "<kind>: <place>" (for example "phone: request.url" or
// "email: request.header.X"), so this fails open (returns true) unless every
// listed entry is a known non-URL location.
func mockMayHaveMaskedURL(m *models.Mock) bool {
	if !mockMadeWithPIIMasking(m) {
		return false
	}
	fields := strings.TrimSpace(m.Spec.Metadata[piiFieldsMetadataKey])
	if fields == "" {
		return true
	}
	sawEntry := false
	for _, part := range strings.Split(fields, ",") {
		f := strings.ToLower(strings.TrimSpace(part))
		if f == "" {
			continue
		}
		sawEntry = true
		if strings.Contains(f, "...") || strings.Contains(f, "\u2026") || strings.Contains(f, "and more") {
			return true
		}
		if idx := strings.IndexByte(f, ':'); idx >= 0 {
			f = strings.TrimSpace(f[idx+1:])
		}
		if !isKnownNonURLPIIField(f) {
			return true
		}
	}
	return !sawEntry
}

func isKnownNonURLPIIField(f string) bool {
	return f == "request.header" || strings.HasPrefix(f, "request.header.") ||
		f == "request.body" || strings.HasPrefix(f, "request.body.") ||
		f == "request.form" || strings.HasPrefix(f, "request.form.") ||
		f == "response" || strings.HasPrefix(f, "response.") ||
		f == "header" || strings.HasPrefix(f, "header.") ||
		f == "body" || strings.HasPrefix(f, "body.") ||
		f == "resp" || strings.HasPrefix(f, "resp.")
}

// strictMaskedPathUniqueFits runs ONLY after the strict pass finds zero fits
// and ONLY considers unused recordings made with PII masking. One path segment
// OR one query parameter value may differ when everything else (method,
// headers, body, clocks, all other segments and query params) matches
// strictly. Multiple unused look-alike recordings are served in recorded order
// with one per-set notice.
func strictMaskedPathUniqueFits(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, bool, error) {
	if input == nil || input.url == nil {
		return nil, false, nil
	}
	seen := make(map[*models.Mock]struct{}, len(pool))
	var ownFits, otherFits []*models.Mock
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || !mockMayHaveMaskedURL(m) {
			continue
		}
		if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) || skipLaterPauseConcurrentHTTPWrite(mockDb, input, m) {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		if !strictMaskedPathMatchesMock(ctx, input, live, m, n) {
			continue
		}
		if own != nil && own(m) {
			ownFits = append(ownFits, m)
		} else {
			otherFits = append(otherFits, m)
		}
	}
	active := otherFits
	if len(ownFits) > 0 {
		active = ownFits
	}
	if len(active) == 0 {
		return nil, false, nil
	}
	// Same host always comes first: narrow to same-host fits whenever any exist
	// so two PII-masked recordings on different hosts do not falsely collide.
	if sameHost, _ := partitionByDest(active, live); len(sameHost) > 0 {
		active = sameHost
	}
	if len(active) > 1 {
		sort.SliceStable(active, func(i, j int) bool {
			return recordedBefore(active[i], active[j])
		})
	}
	return active, true, nil
}

func strictMaskedPathMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise) bool {
	r := m.Spec.HTTPReq
	if r == nil || string(r.Method) != input.method {
		return false
	}
	if len(strictDestinationDiff(live, m)) > 0 {
		return false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	recPath, recQuery := recordedStrictURL(m)
	livePath, liveQuery := input.url.Path, input.url.Query()
	if len(m.Noise) > 0 && hasURLRedaction() {
		k.recRawPath = rawURLPathOnly(r.URL)
		k.liveRawPath = input.url.EscapedPath()
	}

	pathSegDiffs, pathSameShape := countMaskedPathSegmentDiffs(recPath, livePath, n.url)
	if !pathSameShape || pathSegDiffs > 1 {
		return false
	}
	if pathSegDiffs == 1 {
		// One path segment differs -> query must match strictly.
		if len(k.queryDiffs(recQuery, liveQuery)) > 0 {
			return false
		}
	} else {
		// Path matched strictly -> require exactly one differing query value
		// (same key set, same arity, no missing or extra query keys).
		if !exactlyOneQueryValueDiffers(recQuery, liveQuery) {
			return false
		}
	}
	if len(k.headerDiffsWithVerdict(r.Header, input.header, input.sentBody(), k.n.absentVerdictFor(m), liveHost(input))) > 0 {
		return false
	}
	if len(k.bodyDiffs(r, input)) > 0 {
		return false
	}
	return len(k.clockDiffs(ctx, input, m)) == 0
}

func countMaskedPathSegmentDiffs(recPath, livePath string, urlNoise []*regexp.Regexp) (int, bool) {
	rSegs := splitCleanPathSegments(maskURLNoise(recPath, urlNoise))
	lSegs := splitCleanPathSegments(maskURLNoise(livePath, urlNoise))
	if len(rSegs) != len(lSegs) {
		return 0, false
	}
	diffs := 0
	for i := range rSegs {
		if rSegs[i] != lSegs[i] {
			diffs++
			if diffs > 1 {
				return diffs, true
			}
		}
	}
	return diffs, true
}

func splitCleanPathSegments(p string) []string {
	trimmed := strings.TrimPrefix(p, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func exactlyOneQueryValueDiffers(recQ, liveQ url.Values) bool {
	if len(recQ) != len(liveQ) {
		return false
	}
	diffs := 0
	for k, rv := range recQ {
		lv, ok := liveQ[k]
		if !ok || len(rv) != len(lv) {
			return false
		}
		if sameMembers(rv, lv) {
			continue
		}
		if len(rv) != 1 {
			return false
		}
		diffs++
		if diffs > 1 {
			return false
		}
	}
	return diffs == 1
}

func (h *HTTP) strictServeMaskedPathFits(ctx context.Context, input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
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
	member := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		return strictFitsMock(ctx, input, live, m, n) || strictMaskedPathMatchesMock(ctx, input, live, m, n)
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
	h.emitMaskedPathNoticeOnce(mockDb, input, served)
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, served, n)
	return served, nil, false, nil
}

func (h *HTTP) emitMaskedPathNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock) {
	mockName := ""
	if served != nil {
		mockName = served.Name
	}
	integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindUncomparedPayload,
		MockName: mockName,
		Field:    "url",
		Reason:   integrations.UncertainReasonUncomparedPayload,
	})
	if h.Logger == nil {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	if pairs == nil {
		return
	}
	route := noticeRouteKey(input, served)
	if pairs.EmitNoticeOnce("masked_path:" + route) {
		h.Logger.Info("http: served PII-masked recording with one differing URL segment or query value",
			zap.String("route", route))
	}
}
