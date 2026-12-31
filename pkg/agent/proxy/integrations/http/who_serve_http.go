package http

import (
	"bytes"
	"context"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type httpWhoServeAdapter struct {
	h              *HTTP
	ctx            context.Context
	input          *req
	liveDest       destination
	db             integrations.MockMemDb
	rootDb         integrations.MockMemDb
	strict         strictNoise
	unmaskedStrict strictNoise
	exactForCall   bool
	outsideForCall bool
	unusedOnly     bool
	headerNoise    map[string][]string
	userBodyNoise  map[string][]string
	urlNoise       []string
	normPath       string
	hasPathWHO     bool
	shapeKey       string
	diskKeys       []string
}

func httpPathHasWHOOrEmailSegment(path string) bool {
	for _, seg := range pathSegments(path) {
		if seg == "" {
			continue
		}
		if strings.Contains(seg, "@") || mocknoise.IsWHOValuePrefix(seg) {
			return true
		}
	}
	return false
}

func httpHeaderIsFormURLEncoded(hdr map[string][]string) bool {
	for k, vs := range hdr {
		if strings.EqualFold(k, "content-type") {
			for _, v := range vs {
				if strings.Contains(strings.ToLower(v), "application/x-www-form-urlencoded") {
					return true
				}
			}
		}
	}
	return false
}

func httpRawHeaderMapIsFormURLEncoded(hdr map[string]string) bool {
	for k, v := range hdr {
		if strings.EqualFold(k, "content-type") &&
			strings.Contains(strings.ToLower(v), "application/x-www-form-urlencoded") {
			return true
		}
	}
	return false
}

func newHTTPWhoServeAdapter(
	ctx context.Context,
	h *HTTP,
	input *req,
	liveDest destination,
	db, rootDb integrations.MockMemDb,
	strict strictNoise,
	exactForCall, outsideForCall bool,
	headerNoise, userBodyNoise map[string][]string,
	urlNoise []string,
) *httpWhoServeAdapter {
	normPath := normalizeExactPath(input.url.Path)
	segs := pathSegments(normPath)
	hasPathWHO := httpPathHasWHOOrEmailSegment(normPath)

	destKey := strings.ToLower(strings.TrimSpace(liveDest.host))
	if destKey == "" {
		destKey = strings.ToLower(strings.TrimSpace(liveDest.key))
	}
	shapePath := normPath
	var diskKeys []string
	if hasPathWHO {
		shapePath = idKey(input.method, normPath)
		diskKeys = []string{requestKeyShape(input.method, len(segs))}
	} else {
		target := strings.TrimSpace(input.header.Get(amzTargetHeader))
		diskKeys = []string{
			requestKeyExact(input.method, segs, target),
			requestKeyLearned(input.method, len(segs)),
		}
	}

	return &httpWhoServeAdapter{
		h:              h,
		ctx:            ctx,
		input:          input,
		liveDest:       liveDest,
		db:             db,
		rootDb:         rootDb,
		strict:         strict,
		unmaskedStrict: unmaskedStrictNoise(strict),
		exactForCall:   exactForCall,
		outsideForCall: outsideForCall,
		unusedOnly:     !isReadOnlyHTTPInput(input) || !outsideForCall,
		headerNoise:    headerNoise,
		userBodyNoise:  userBodyNoise,
		urlNoise:       urlNoise,
		normPath:       normPath,
		hasPathWHO:     hasPathWHO,
		shapeKey:       "http|" + input.method + "|" + destKey + "|" + shapePath,
		diskKeys:       diskKeys,
	}
}

func (a *httpWhoServeAdapter) Kind() models.Kind { return models.HTTP }

func (a *httpWhoServeAdapter) ShapeKey() string { return a.shapeKey }

func (a *httpWhoServeAdapter) matchesShapeMock(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if string(m.Spec.HTTPReq.Method) != a.input.method {
		return false
	}
	if !sameDestination(a.liveDest, recordedDestination(m)) {
		return false
	}
	recPath, _ := recordedURL(m.Spec.HTTPReq)
	recNorm := normalizeExactPath(recPath)
	if a.hasPathWHO {
		return idKey(a.input.method, recNorm) == idKey(a.input.method, a.normPath)
	}
	return recNorm == a.normPath
}

func (a *httpWhoServeAdapter) StreamShape(ctx context.Context, visit func(*models.Mock) bool) (bool, error) {
	if a.rootDb == nil {
		return false, nil
	}
	seen := make(map[string]struct{}, 64)
	deliver := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return true
		}
		if !a.matchesShapeMock(m) {
			return true
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return true
			}
			seen[m.Name] = struct{}{}
		}
		return visit(m)
	}

	// Fast keyed set-wide streaming from DiskMocks (decodes requests-only,
	// 0 HTTPResp decodes, includes all pauses so set-wide WhoServe index is complete).
	var streamErr error
	usedIdx, rErr := integrations.RangeAllRecordedSetByKeys(a.rootDb, models.HTTP, a.diskKeys, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			streamErr = ctx.Err()
			return false
		}
		m, lErr := load()
		if lErr != nil {
			streamErr = lErr
			return false
		}
		return deliver(m)
	})
	if streamErr != nil {
		return false, streamErr
	}
	if rErr != nil {
		return false, rErr
	}
	if usedIdx {
		return true, nil
	}

	// Requests-only full recorded set scan for stores without key index.
	whole, reqErr := integrations.RangeAllRecordedSetRequestsOnly(a.rootDb, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			streamErr = ctx.Err()
			return false
		}
		m, lErr := load()
		if lErr != nil {
			streamErr = lErr
			return false
		}
		return deliver(m)
	})
	if streamErr != nil {
		return false, streamErr
	}
	if reqErr != nil {
		return false, reqErr
	}
	if whole {
		return true, nil
	}

	// Complete recorded-set fallback (covers stores wiring SetRecordedAll).
	wholeAll, allErr := integrations.RangeAllRecordedSet(a.rootDb, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			streamErr = ctx.Err()
			return false
		}
		m, lErr := load()
		if lErr != nil {
			streamErr = lErr
			return false
		}
		return deliver(m)
	})
	if streamErr != nil {
		return false, streamErr
	}
	if allErr != nil {
		return false, allErr
	}
	if wholeAll {
		return true, nil
	}

	// Pure in-memory store fallback (only when no off-heap disk window exists).
	if _, hasWin := a.rootDb.(integrations.WindowMockByNameLoader); !hasWin {
		if unfilt, uErr := a.rootDb.GetUnFilteredMocks(); uErr == nil {
			for _, m := range unfilt {
				if !deliver(m) {
					return true, nil
				}
			}
		}
		if filt, fErr := a.rootDb.GetFilteredMocks(); fErr == nil {
			for _, m := range filt {
				if !deliver(m) {
					return true, nil
				}
			}
		}
		return true, nil
	}
	return false, nil
}

func (a *httpWhoServeAdapter) ExtractMock(m *models.Mock) integrations.WhoServeExtract {
	if m == nil || m.Spec.HTTPReq == nil {
		return integrations.WhoServeExtract{Skip: true}
	}
	if isOpenAtStop(m) || isExpectContinueRefused(m) || hasVariables(m) || len(m.Spec.Correlations) > 0 || (mockHasRedactedURLSlot(m) && !mockMadeWithPIIMasking(m)) {
		return integrations.WhoServeExtract{Undecided: true}
	}
	r := m.Spec.HTTPReq
	var ext integrations.WhoServeExtract

	rawBody := strings.TrimSpace(r.Body)
	if len(rawBody) >= 2 && (rawBody[0] == '{' || rawBody[0] == '[') {
		ext.JSONBody = []byte(rawBody)
		ext.JSONPrefix = "body"
	} else if len(rawBody) > 0 && httpRawHeaderMapIsFormURLEncoded(r.Header) {
		if vals, err := url.ParseQuery(r.Body); err == nil && len(vals) > 0 {
			keys := make([]string, 0, len(vals))
			for k := range vals {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				field := "body." + k
				isWhoField := mocknoise.IsWHOField(field)
				vs := append([]string(nil), vals[k]...)
				sort.Strings(vs)
				for _, v := range vs {
					ext.Fields = append(ext.Fields, integrations.WhoServeField{
						Field: field,
						Value: v,
						Who:   isWhoField || mocknoise.IsWHOValuePrefix(v),
					})
				}
			}
		} else if err != nil {
			return integrations.WhoServeExtract{Undecided: true}
		}
	}

	if strings.Contains(r.URL, "?") || len(r.URLParams) > 0 {
		_, recQ := recordedURL(r)
		if len(recQ) > 0 {
			qKeys := make([]string, 0, len(recQ))
			for k := range recQ {
				qKeys = append(qKeys, k)
			}
			sort.Strings(qKeys)
			for _, k := range qKeys {
				field := "query." + k
				isWhoField := mocknoise.IsWHOField(field)
				vs := append([]string(nil), recQ[k]...)
				sort.Strings(vs)
				for _, v := range vs {
					ext.Fields = append(ext.Fields, integrations.WhoServeField{
						Field: field,
						Value: v,
						Who:   isWhoField || mocknoise.IsWHOValuePrefix(v),
					})
				}
			}
		}
	}

	if len(r.Header) > 0 {
		for k, v := range r.Header {
			lk := strings.ToLower(k)
			field := "header." + lk
			if !mocknoise.IsWHOField(field) {
				continue
			}
			ext.Fields = append(ext.Fields, integrations.WhoServeField{
				Field: field,
				Value: v,
				Who:   true,
			})
		}
	}

	if a.hasPathWHO {
		recPath, _ := recordedURL(r)
		for i, seg := range pathSegments(normalizeExactPath(recPath)) {
			if seg == "" {
				continue
			}
			if strings.Contains(seg, "@") || mocknoise.IsWHOValuePrefix(seg) || mockMayHaveMaskedURL(m) {
				ext.Fields = append(ext.Fields, integrations.WhoServeField{
					Field: "url.path." + strconv.Itoa(i),
					Value: seg,
					Who:   true,
				})
			}
		}
	}

	return ext
}

func (a *httpWhoServeAdapter) ExtractLive() (integrations.WhoServeExtract, bool) {
	if a.input == nil || a.input.url == nil {
		return integrations.WhoServeExtract{}, false
	}
	var ext integrations.WhoServeExtract
	trimmed := bytes.TrimSpace(a.input.body)
	if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
		ext.JSONBody = trimmed
		ext.JSONPrefix = "body"
	} else if len(trimmed) > 0 && httpHeaderIsFormURLEncoded(a.input.header) {
		vals, err := url.ParseQuery(string(a.input.body))
		if err != nil {
			return integrations.WhoServeExtract{}, false
		}
		keys := make([]string, 0, len(vals))
		for k := range vals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			field := "body." + k
			isWhoField := mocknoise.IsWHOField(field)
			vs := append([]string(nil), vals[k]...)
			sort.Strings(vs)
			for _, v := range vs {
				ext.Fields = append(ext.Fields, integrations.WhoServeField{
					Field: field,
					Value: v,
					Who:   isWhoField || mocknoise.IsWHOValuePrefix(v),
				})
			}
		}
	}

	if a.input.url.RawQuery != "" {
		q, err := url.ParseQuery(a.input.url.RawQuery)
		if err != nil {
			return integrations.WhoServeExtract{}, false
		}
		qKeys := make([]string, 0, len(q))
		for k := range q {
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		for _, k := range qKeys {
			field := "query." + k
			isWhoField := mocknoise.IsWHOField(field)
			vs := append([]string(nil), q[k]...)
			sort.Strings(vs)
			for _, v := range vs {
				ext.Fields = append(ext.Fields, integrations.WhoServeField{
					Field: field,
					Value: v,
					Who:   isWhoField || mocknoise.IsWHOValuePrefix(v),
				})
			}
		}
	}

	if len(a.input.header) > 0 {
		hKeys := make([]string, 0, len(a.input.header))
		for k := range a.input.header {
			hKeys = append(hKeys, k)
		}
		sort.Strings(hKeys)
		for _, k := range hKeys {
			lk := strings.ToLower(k)
			field := "header." + lk
			if !mocknoise.IsWHOField(field) {
				continue
			}
			vs := a.input.header[k]
			if len(vs) == 0 {
				continue
			}
			ext.Fields = append(ext.Fields, integrations.WhoServeField{
				Field: field,
				Value: strings.Join(vs, ","),
				Who:   true,
			})
		}
	}

	if a.hasPathWHO {
		for i, seg := range pathSegments(a.normPath) {
			if seg == "" {
				continue
			}
			if strings.Contains(seg, "@") || mocknoise.IsWHOValuePrefix(seg) {
				ext.Fields = append(ext.Fields, integrations.WhoServeField{
					Field: "url.path." + strconv.Itoa(i),
					Value: seg,
					Who:   true,
				})
			}
		}
	}

	return ext, true
}

func (a *httpWhoServeAdapter) hydrateLoadedMock(mk *models.Mock) *models.Mock {
	if mk == nil {
		return nil
	}
	if mk.Spec.HTTPResp == nil || mk.HasSpilledResponse() {
		if h, err := withResponse(mk); err == nil && h != nil {
			return h
		}
	}
	return mk
}

func (a *httpWhoServeAdapter) LoadByName(_ context.Context, name string) (*models.Mock, bool, error) {
	if name == "" {
		return nil, false, nil
	}
	if mk, supported, err := integrations.LoadWindowMockByName(a.db, models.HTTP, name); err != nil {
		return nil, false, err
	} else if supported && mk != nil {
		return a.hydrateLoadedMock(mk), true, nil
	}
	if a.rootDb != nil && a.rootDb != a.db {
		if mk, supported, err := integrations.LoadWindowMockByName(a.rootDb, models.HTTP, name); err != nil {
			return nil, false, err
		} else if supported && mk != nil {
			return a.hydrateLoadedMock(mk), true, nil
		}
	}
	// Fallback for mocks outside the active view's hydrate window (e.g. a
	// later-pause recording or a different test's sample mock needed for
	// one-time remasker hydration): match name via set-wide keyed scan and decode
	// ONLY the single matching entry.
	if a.rootDb != nil && len(a.diskKeys) > 0 {
		var found *models.Mock
		var loadErr error
		usedIdx, rErr := integrations.RangeAllRecordedSetByKeys(a.rootDb, models.HTTP, a.diskKeys, func(candName string, load func() (*models.Mock, error)) bool {
			if candName != name {
				return true
			}
			mk, lErr := load()
			if lErr != nil {
				loadErr = lErr
				return false
			}
			found = mk
			return false
		})
		if loadErr != nil {
			return nil, false, loadErr
		}
		if rErr != nil {
			return nil, false, rErr
		}
		if usedIdx && found != nil {
			return a.hydrateLoadedMock(found), true, nil
		}
	}
	// Pure in-memory store fallback.
	if unfilt, err := a.db.GetUnFilteredMocks(); err == nil {
		for _, m := range unfilt {
			if m != nil && m.Name == name {
				return a.hydrateLoadedMock(m), true, nil
			}
		}
	}
	if filt, err := a.db.GetFilteredMocks(); err == nil {
		for _, m := range filt {
			if m != nil && m.Name == name {
				return a.hydrateLoadedMock(m), true, nil
			}
		}
	}
	return nil, false, nil
}

func normalizeHTTPPIIDiffPath(p string) string {
	s := strings.ToLower(strings.TrimSpace(p))
	if !strings.Contains(s, "[") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		b.WriteByte(s[i])
		if s[i] == '[' {
			j := i + 1
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if j > i+1 && j < len(s) && s[j] == ']' {
				i = j - 1
			}
		}
	}
	return b.String()
}

// httpPIIMetaKindForPath resolves the recorder's PII kind (e.g. "email") for
// diffPath from m.Spec.Metadata["keployPIIFields"], returning "" if none matches.
func httpPIIMetaKindForPath(m *models.Mock, diffPath string) string {
	if m == nil || m.Spec.Metadata == nil {
		return ""
	}
	raw := strings.TrimSpace(m.Spec.Metadata[piiFieldsMetadataKey])
	if raw == "" {
		return ""
	}
	normDiff := normalizeHTTPPIIDiffPath(diffPath)
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		lhs, rhs, hasColon := strings.Cut(entry, ":")
		if !hasColon {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(lhs))
		place := normalizeHTTPPIIDiffPath(rhs)
		if strings.ContainsAny(kind, ".[]") && !strings.ContainsAny(place, ".[]") {
			kind, place = place, kind
		}
		place = strings.TrimPrefix(place, "request.")
		place = strings.TrimPrefix(place, "req.")
		if strings.HasPrefix(place, "url.query.") {
			place = strings.TrimPrefix(place, "url.")
		}
		if place == normDiff ||
			"body."+place == normDiff ||
			strings.TrimPrefix(normDiff, "body.") == place ||
			(place == "body" && strings.HasPrefix(normDiff, "body.")) ||
			(place == "query" && strings.HasPrefix(normDiff, "query.")) ||
			(place == "header" && strings.HasPrefix(normDiff, "header.")) ||
			((place == "url" || place == "path" || strings.HasPrefix(place, "url.path.")) && normDiff == "path") {
			return kind
		}
	}
	return ""
}

type httpRemaskDiffStatus uint8

const (
	httpRemaskDiffNotPII httpRemaskDiffStatus = iota
	httpRemaskDiffMatched
	httpRemaskDiffMismatch
	httpRemaskDiffUnavailable
)

func httpDiffRemaskStatus(m *models.Mock, d strictField) httpRemaskDiffStatus {
	if !mockMadeWithPIIMasking(m) {
		return httpRemaskDiffNotPII
	}
	kind := httpPIIMetaKindForPath(m, d.diff.Path)
	if kind == "" {
		return httpRemaskDiffNotPII
	}
	recVal := unquoteStrictDiffVal(d.diff.Expected)
	liveVal := unquoteStrictDiffVal(d.diff.Actual)
	if recVal == "" || liveVal == "" {
		return httpRemaskDiffUnavailable
	}
	if d.diff.Path == "path" {
		recSegs := pathSegments(normalizeExactPath(recVal))
		liveSegs := pathSegments(normalizeExactPath(liveVal))
		if len(recSegs) == 0 || len(recSegs) != len(liveSegs) {
			return httpRemaskDiffUnavailable
		}
		for i := range recSegs {
			if recSegs[i] == liveSegs[i] {
				continue
			}
			remasked, ok := mocknoise.RemaskRegisteredValue(m, "url.path."+strconv.Itoa(i), kind, liveSegs[i])
			if !ok || remasked == "" {
				return httpRemaskDiffUnavailable
			}
			if remasked != recSegs[i] && !(kind == "email" && strings.EqualFold(remasked, recSegs[i])) {
				return httpRemaskDiffMismatch
			}
		}
		return httpRemaskDiffMatched
	}
	remasked, ok := mocknoise.RemaskRegisteredValue(m, d.diff.Path, kind, liveVal)
	if !ok || remasked == "" {
		return httpRemaskDiffUnavailable
	}
	if remasked == recVal || (kind == "email" && strings.EqualFold(remasked, recVal)) {
		return httpRemaskDiffMatched
	}
	return httpRemaskDiffMismatch
}

func httpDiffRemaskProven(m *models.Mock, d strictField) bool {
	return httpDiffRemaskStatus(m, d) == httpRemaskDiffMatched
}

func httpWhoServeDiffIsSafeDynamicNonWHO(d strictField, opts dynamicval.Options) bool {
	recVal := unquoteStrictDiffVal(d.diff.Expected)
	liveVal := unquoteStrictDiffVal(d.diff.Actual)
	if recVal == "" || liveVal == "" {
		return false
	}
	if mocknoise.IsWHOField(d.diff.Path) || mocknoise.IsWHOValuePrefix(recVal) || mocknoise.IsWHOValuePrefix(liveVal) {
		return false
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict(d.diff.Path, recVal, liveVal, opts); v == dynamicval.VerdictAppMinted {
		return true
	}
	// Fresh RFC 4122/9562 UUID (e.g. per-request request_id) beside a remask-proven
	// customer field when origin indexing is incomplete/pause-scoped: accept only
	// when neither value is a WHO field and liveVal is not known from another call.
	if dynamicval.IsUUID(recVal) && dynamicval.IsUUID(liveVal) {
		if opts.IsKnownValue != nil && opts.IsKnownValue(liveVal) {
			return false
		}
		if opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(liveVal) {
			return false
		}
		return true
	}
	return false
}

func (a *httpWhoServeAdapter) CompareOne(cand *models.Mock) integrations.WhoCompareVerdict {
	if cand == nil || cand.Spec.HTTPReq == nil {
		return integrations.WhoCompareNoMatch
	}
	if !a.matchesShapeMock(cand) {
		return integrations.WhoCompareNoMatch
	}
	if isOpenAtStop(cand) || isExpectContinueRefused(cand) || hasVariables(cand) || len(cand.Spec.Correlations) > 0 {
		return integrations.WhoCompareNeedFullDecision
	}
	if integrations.RefusesAnswer(a.db, cand) {
		return integrations.WhoCompareNoMatch
	}
	if a.outsideForCall {
		if curPause, sched, hasSched := integrations.CurrentPauseIndex(a.db); hasSched {
			if recPause, placed := integrations.RecordingPauseIndex(sched, cand); placed && recPause > curPause {
				return integrations.WhoCompareOutOfWindow
			}
		}
	} else if a.exactForCall && cand.TestModeInfo.Lifetime == models.LifetimePerTest && !integrations.OwnedByOpenTest(a.db, cand) {
		return integrations.WhoCompareOutOfWindow
	}
	if a.unusedOnly && integrations.IsRecordingUsed(a.db, cand) {
		return integrations.WhoCompareNoMatch
	}

	unmaskedDiffs := strictDiff(a.ctx, a.input, a.liveDest, cand, a.unmaskedStrict)
	if len(unmaskedDiffs) == 0 {
		return integrations.WhoCompareServe
	}

	// Fast remask-proven PII match: every differing PII field is cryptographically
	// proven by RemaskRegisteredValue(cand, path, kind, live) == rec, and any
	// companion non-WHO dynamic field (such as a fresh UUID request_id or moved
	// timestamp) is verified via dynamicval, so CompareOne serves directly without
	// falling through to a cohort load. If any PII field remasks to a different
	// recorded value, reject this candidate directly as WhoCompareNoMatch.
	if mockMadeWithPIIMasking(cand) {
		allProven := true
		anyRemaskMatched := false
		var dynOpts dynamicval.Options
		dynOptsReady := false
		for _, d := range unmaskedDiffs {
			switch httpDiffRemaskStatus(cand, d) {
			case httpRemaskDiffMatched:
				anyRemaskMatched = true
				continue
			case httpRemaskDiffMismatch:
				return integrations.WhoCompareNoMatch
			case httpRemaskDiffUnavailable:
				allProven = false
			case httpRemaskDiffNotPII:
				// Allow explicitly user-configured noise alongside remask-proven PII.
				if len(a.headerNoise) > 0 && strings.HasPrefix(d.diff.Path, "header.") {
					if _, ok := a.headerNoise[strings.TrimPrefix(d.diff.Path, "header.")]; ok {
						continue
					}
				}
				if len(a.userBodyNoise) > 0 && httpMockNoiseCoversField(mapKeysSlice(a.userBodyNoise), d.diff.Path) {
					continue
				}
				if !dynOptsReady {
					dynOpts = integrations.DynamicValOptions(a.db, recordedTimestampOf(cand))
					dynOptsReady = true
				}
				if httpWhoServeDiffIsSafeDynamicNonWHO(d, dynOpts) {
					continue
				}
				allProven = false
			}
			if !allProven {
				break
			}
		}
		if allProven && anyRemaskMatched {
			return integrations.WhoCompareServe
		}
	}

	// Not a direct exact/remask-proven match: let full path decide if no later
	// candidate for this customer matches directly.
	return integrations.WhoCompareNeedFullDecision
}

func mapKeysSlice(m map[string][]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (a *httpWhoServeAdapter) DecideFull(_ context.Context, _ func(visit func(*models.Mock) bool) (whole bool, err error)) (integrations.WhoServeOutcome, *models.Mock, error) {
	return integrations.WhoServeFallthrough, nil, nil
}

// tryHTTPWhoServe runs shared WhoServe before HTTP cohort loading.
// On WhoServeServe, it atomically claims the chosen recording (retrying on
// concurrent claim contention) so 0 calls hit the slow cohort load.
// On WhoServeRefuse, it returns WhoServeRefuse immediately (0 candidate loads).
func (h *HTTP) tryHTTPWhoServe(
	ctx context.Context,
	input *req,
	db, base integrations.MockMemDb,
	exactForCall, outsideForCall, noiseStrict bool,
	headerNoise, userBodyNoise map[string][]string,
	urlNoise []string,
) (integrations.WhoServeOutcome, *models.Mock, error) {
	if input == nil || input.url == nil || db == nil {
		return integrations.WhoServeFallthrough, nil, nil
	}
	rootDb, _ := cacheKeyBase(db)
	if rootDb == nil {
		rootDb = base
	}
	if rootDb == nil {
		rootDb = db
	}

	liveDest := liveDestination(ctx, input)
	strict := h.newStrictNoiseFor(ctx, input, headerNoise, userBodyNoise, urlNoise).withSources(db)
	strict.noiseStrict = noiseStrict
	adapter := newHTTPWhoServeAdapter(ctx, h, input, liveDest, db, rootDb, strict, exactForCall, outsideForCall, headerNoise, userBodyNoise, urlNoise)
	// WhoServe derives MockReplaySession, InboundOriginOf, PrebuiltOriginIndex,
	// and DeliveredPIIMaskedFakes directly from db in O(1) without triggering a
	// full-set DynamicVal origin scan on every call.
	opts := integrations.WhoServeOptions{
		UserNoise: userBodyNoise,
	}

	const maxClaimAttempts = 4
	for attempt := 0; attempt < maxClaimAttempts; attempt++ {
		res := integrations.WhoServe(ctx, db, adapter, opts)
		if res.Err != nil {
			return integrations.WhoServeFallthrough, nil, res.Err
		}
		switch res.Outcome {
		case integrations.WhoServeRefuse:
			return integrations.WhoServeRefuse, nil, nil
		case integrations.WhoServeServe:
			if res.Chosen == nil {
				return integrations.WhoServeFallthrough, nil, nil
			}
			if integrations.WindowKindActive(rootDb, models.HTTP) {
				_ = integrations.AdmitWindowMock(rootDb, res.Chosen)
			}
			served, claimed, cErr := h.claim(ctx, res.Chosen, db, nil, nil)
			if cErr != nil {
				return integrations.WhoServeFallthrough, nil, cErr
			}
			if !claimed && outsideForCall {
				if claimer, ok := db.(integrations.AppStartDiskClaimer); ok {
					okDisk, _, refused := claimer.ClaimAppStartDiskMock(res.Chosen, adapter.unusedOnly)
					if !refused && okDisk {
						if hydrated, wErr := withResponse(res.Chosen); wErr == nil && hydrated != nil {
							served, claimed = hydrated, true
						}
					}
				}
			}
			if claimed && served != nil {
				if outsideForCall {
					h.noteOutsideTestServe(ctx, input, db, served, headerNoise, userBodyNoise, urlNoise, false)
				}
				return integrations.WhoServeServe, served, nil
			}
			// Another concurrent goroutine claimed this mock first; retry so
			// WhoServe picks the next unused recording for the same customer.
			continue
		default:
			return integrations.WhoServeFallthrough, nil, nil
		}
	}
	return integrations.WhoServeFallthrough, nil, nil
}
