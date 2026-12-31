package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	httpStartKeyPrefixExact  = "h1ss:e:"
	httpStartKeyPrefixWHO    = "h1ss:w:"
	httpStartKeyPrefixScalar = "h1ss:s:"
	httpStartKeyGuard        = "h1ss:g:guard"
	httpStartMaxScalarKeys   = 24
	httpStartMaxBodyKeyBytes = 64 * 1024
)

func httpStartHashKey(prefix, payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return prefix + base64.RawURLEncoding.EncodeToString(sum[:8])
}

func httpStartCanonicalQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	return q.Encode()
}

func httpStartExactKey(method, path, rawQuery string, body []byte) string {
	if len(body) > httpStartMaxBodyKeyBytes {
		return ""
	}
	path = normalizeExactPath(path)
	cq := httpStartCanonicalQuery(rawQuery)
	var b strings.Builder
	b.Grow(len(method) + len(path) + len(cq) + len(body) + 4)
	b.WriteString(method)
	b.WriteByte('\x00')
	b.WriteString(path)
	b.WriteByte('\x00')
	b.WriteString(cq)
	b.WriteByte('\x00')
	b.Write(body)
	return httpStartHashKey(httpStartKeyPrefixExact, b.String())
}

func httpStartWHOKeys(method, path string, who mocknoise.StartWHOSet) []string {
	if !who.Complete || len(who.Places) == 0 {
		return nil
	}
	path = normalizeExactPath(path)
	out := make([]string, 0, len(who.Places))
	seen := make(map[string]struct{}, len(who.Places))
	for _, p := range who.Places {
		if p.Path == "" || p.Value == "" {
			continue
		}
		k := httpStartHashKey(httpStartKeyPrefixWHO, method+"\x00"+path+"\x00"+p.Path+"="+p.Value)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

func httpStartExtractScalarKeys(method, path, rawQuery string, body []byte, hasWHO bool) (keys []string, incomplete bool) {
	path = normalizeExactPath(path)
	keys = make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	add := func(payload string) {
		if len(keys) >= httpStartMaxScalarKeys {
			incomplete = true
			return
		}
		k := httpStartHashKey(httpStartKeyPrefixScalar, method+"\x00"+path+"\x00"+payload)
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}

	if rawQuery != "" {
		if q, err := url.ParseQuery(rawQuery); err == nil && len(q) > 0 {
			qKeys := make([]string, 0, len(q))
			for k := range q {
				qKeys = append(qKeys, k)
			}
			sort.Strings(qKeys)
			for _, k := range qKeys {
				vals := append([]string(nil), q[k]...)
				sort.Strings(vals)
				for _, v := range vals {
					add("q:" + k + "=" + v)
				}
			}
		} else if err != nil {
			incomplete = true
		}
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > httpStartMaxBodyKeyBytes {
		incomplete = true
	} else if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
		res := integrations.ExtractJSONWHOPlaces(trimmed, integrations.JSONWHOExtractOptions{
			PathPrefix:         "body",
			MockKind:           models.HTTP,
			IncludePlainNonWHO: true,
		})
		if !res.Complete {
			incomplete = true
		} else {
			for _, k := range res.Keys {
				if k.Who || k.Field == "" || k.Value == "" {
					continue
				}
				add("b:" + k.Field + "=" + k.Value)
			}
		}
	}

	// Only index path segments when neither WHO nor query/body scalars exist,
	// so static route prefixes (e.g. /v1/bootstrap) never bloat high-volume indexes.
	if !hasWHO && len(keys) == 0 {
		segs := pathSegments(path)
		for i, seg := range segs {
			if seg == "" {
				continue
			}
			add("p:" + strconv.Itoa(i) + ":" + seg)
		}
	}
	return keys, incomplete
}

func httpMockHasPIIFields(m *models.Mock) bool {
	return m != nil && m.Spec.Metadata != nil && strings.TrimSpace(m.Spec.Metadata["keployPIIFields"]) != ""
}

// httpAppStartRequestKeys returns compact app-start keys for HTTP recordings
// (including LifetimePerTest recordings emitted by the recorder before the
// first test starts) so StartServe resolves differing app-start calls in O(1)
// and proves 0-decode FastNoMatch when GuardKeys is empty.
func httpAppStartRequestKeys(m *models.Mock) []string {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil
	}
	if isOpenAtStop(m) || isExpectContinueRefused(m) || hasVariables(m) ||
		len(m.Spec.Correlations) > 0 || len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 ||
		mockHasRedactedURLSlot(m) || httpMockHasPIIFields(m) ||
		len(m.Spec.HTTPReq.Body) > httpStartMaxBodyKeyBytes {
		return []string{httpStartKeyGuard}
	}
	recWHO := httpStartRecWHO(m)
	if !recWHO.Complete {
		return []string{httpStartKeyGuard}
	}
	r := m.Spec.HTTPReq
	method, path, fastOK := fastIndexedRequest(m)
	rawQuery := ""
	if !fastOK {
		var q url.Values
		path, q = recordedURL(r)
		rawQuery = q.Encode()
		method = string(r.Method)
	} else if u, err := url.Parse(r.URL); err == nil && u != nil {
		rawQuery = u.RawQuery
	}
	bodyBytes := []byte(r.Body)
	ek := httpStartExactKey(method, path, rawQuery, bodyBytes)
	wk := httpStartWHOKeys(method, path, recWHO)
	sk, incomplete := httpStartExtractScalarKeys(method, path, rawQuery, bodyBytes, len(wk) > 0)

	out := make([]string, 0, 2+len(wk)+len(sk))
	if ek != "" {
		out = append(out, ek)
	} else {
		incomplete = true
	}
	out = append(out, wk...)
	out = append(out, sk...)
	if incomplete {
		out = append(out, httpStartKeyGuard)
	}
	return out
}

func httpStartExtraWHOPlaces(path, rawQuery string, headerMap map[string][]string) ([]mocknoise.StartWHOPlace, bool) {
	var extra []mocknoise.StartWHOPlace
	segs := pathSegments(path)
	for i, seg := range segs {
		if seg != "" && mocknoise.IsWHOValuePrefix(seg) {
			extra = append(extra, mocknoise.StartWHOPlace{
				Path:  "url.path." + strconv.Itoa(i),
				Value: seg,
			})
		}
	}
	if rawQuery != "" {
		q, err := url.ParseQuery(rawQuery)
		if err != nil {
			return nil, false
		}
		qKeys := make([]string, 0, len(q))
		for k := range q {
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		for _, k := range qKeys {
			isField := mocknoise.IsWHOField("query." + k)
			vals := append([]string(nil), q[k]...)
			sort.Strings(vals)
			for i, v := range vals {
				if v == "" {
					continue
				}
				if isField || mocknoise.IsWHOValuePrefix(v) {
					p := "query." + k
					if len(vals) > 1 {
						p += "[" + strconv.Itoa(i) + "]"
					}
					extra = append(extra, mocknoise.StartWHOPlace{Path: p, Value: v})
				}
			}
		}
	}
	if len(headerMap) > 0 {
		hKeys := make([]string, 0, len(headerMap))
		for k := range headerMap {
			hKeys = append(hKeys, k)
		}
		sort.Strings(hKeys)
		for _, k := range hKeys {
			lk := strings.ToLower(k)
			if !mocknoise.IsWHOField("header." + lk) {
				continue
			}
			vals := headerMap[k]
			if len(vals) == 0 {
				continue
			}
			joined := strings.Join(vals, ",")
			if joined != "" {
				extra = append(extra, mocknoise.StartWHOPlace{Path: "header." + lk, Value: joined})
			}
		}
	}
	return extra, true
}

func httpStartLiveWHO(input *req) mocknoise.StartWHOSet {
	if input == nil || input.url == nil {
		return mocknoise.StartWHOSet{Complete: false}
	}
	extra, ok := httpStartExtraWHOPlaces(input.url.Path, input.url.RawQuery, input.header)
	if !ok {
		return mocknoise.StartWHOSet{Complete: false}
	}
	trimmed := bytes.TrimSpace(input.body)
	var jsonBody []byte
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		jsonBody = trimmed
	}
	return integrations.ExtractStartWHOFromJSON(jsonBody, integrations.JSONWHOExtractOptions{
		PathPrefix: "body",
		MockKind:   models.HTTP,
	}, extra...)
}

func httpStartRecWHO(rec *models.Mock) mocknoise.StartWHOSet {
	if rec == nil || rec.Spec.HTTPReq == nil {
		return mocknoise.StartWHOSet{Complete: false}
	}
	r := rec.Spec.HTTPReq
	path, recQuery := recordedURL(r)
	hMap := make(map[string][]string, len(r.Header))
	for k, v := range r.Header {
		lk := strings.ToLower(k)
		hMap[lk] = append(hMap[lk], v)
	}
	extra, ok := httpStartExtraWHOPlaces(path, recQuery.Encode(), hMap)
	if !ok {
		return mocknoise.StartWHOSet{Complete: false}
	}
	trimmed := bytes.TrimSpace([]byte(r.Body))
	var jsonBody []byte
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		jsonBody = trimmed
	}
	var piiRaw string
	if rec.Spec.Metadata != nil {
		piiRaw = rec.Spec.Metadata["keployPIIFields"]
	}
	var pm *mocknoise.RequestPlaceMatcher
	if len(rec.Noise) > 0 || len(rec.Spec.ReqBodyNoise) > 0 {
		pm = mocknoise.NewRequestPlaceMatcher(rec)
	}
	return integrations.ExtractStartWHOFromJSON(jsonBody, integrations.JSONWHOExtractOptions{
		PathPrefix:   "body",
		MockKind:     models.HTTP,
		PIIFieldsRaw: piiRaw,
		PlaceMatcher: pm,
	}, extra...)
}

func isJSONContainerBytes(b []byte) bool {
	trimmed := bytes.TrimSpace(b)
	return len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[')
}

// tryHTTPStartServe attempts to resolve an app-start (BeforeFirstTest) HTTP/1.1
// call through the shared keyed mocknoise.StartServe path in O(1) disk loads.
// Returns:
//   - (true, false, served, nil) when answered uniquely;
//   - (false, true, nil, nil) on 0-decode FastNoMatch (caller refuses immediately);
//   - (false, false, nil, nil) to fall through transparently to the existing match cascade.
func (h *HTTP) tryHTTPStartServe(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	strict strictNoise,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
) (hit bool, fastNoMatch bool, served *models.Mock, err error) {
	if input == nil || input.url == nil || mockDb == nil || !isHTTPBeforeFirstTest(mockDb) {
		return false, false, nil, nil
	}
	if integrations.MockReplaySession(mockDb) || len(urlNoise) > 0 || len(userBodyNoise) > 0 {
		return false, false, nil, nil
	}
	idx := integrations.StartServeIndexFor(mockDb, models.HTTP)
	liveWHO := httpStartLiveWHO(input)
	if !liveWHO.Complete {
		return false, false, nil, nil
	}
	exactKey := httpStartExactKey(input.method, input.url.Path, input.url.RawQuery, input.body)
	whoKeys := httpStartWHOKeys(input.method, input.url.Path, liveWHO)
	scalarKeys, _ := httpStartExtractScalarKeys(input.method, input.url.Path, input.url.RawQuery, input.body, len(whoKeys) > 0)
	if exactKey == "" && len(whoKeys) == 0 && len(scalarKeys) == 0 {
		return false, false, nil, nil
	}

	liveDest := liveDestination(ctx, input)
	livePath := input.url.Path
	liveRawQuery := input.url.RawQuery
	liveQuery := input.url.Query()
	liveIsJSON := isJSONContainerBytes(input.body)
	isRead := isReadOnlyHTTPInput(input)
	unusedOnly := !isRead
	now := integrations.AppClockNow(mockDb, time.Now())
	baseOpts := integrations.DynamicValOptions(mockDb, recordedTimestampOf(nil))

	var (
		pairsMu     sync.Mutex
		pairsByMock map[string][]dynamicEchoPair
	)
	eligible := func(rec *models.Mock) bool {
		if rec == nil || rec.Spec.HTTPReq == nil {
			return false
		}
		if isOpenAtStop(rec) || isExpectContinueRefused(rec) || hasVariables(rec) || len(rec.Spec.Correlations) > 0 {
			return false
		}
		if string(rec.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if !sameDestination(liveDest, recordedDestination(rec)) {
			return false
		}
		if unusedOnly && integrations.IsRecordingUsed(mockDb, rec) {
			return false
		}
		return !integrations.RefusesAnswer(mockDb, rec)
	}

	exactEqual := func(rec *models.Mock) bool {
		if !eligible(rec) {
			return false
		}
		return strictFitsMock(ctx, input, liveDest, rec, strict)
	}

	same := func(rec *models.Mock) bool {
		if !eligible(rec) {
			return false
		}
		diffs := strictDiff(ctx, input, liveDest, rec, strict)
		if len(diffs) == 0 {
			return true
		}
		recBody := []byte(rec.Spec.HTTPReq.Body)
		jsonBodyProven := false
		if liveIsJSON && isJSONContainerBytes(recBody) {
			hasBodyDiff := false
			hasNonBodyDiff := false
			for _, d := range diffs {
				if strings.HasPrefix(d.diff.Path, "body") {
					hasBodyDiff = true
				} else {
					hasNonBodyDiff = true
				}
			}
			if hasBodyDiff {
				recAt := recordedTimestampOf(rec)
				if !integrations.JSONBodiesStartEqual(recBody, input.body, integrations.JSONBodyStartEqualOptions{
					AllowDynamicUUID:      true,
					AllowDynamicTimestamp: !recAt.IsZero() && !now.IsZero(),
					RecordedAt:            recAt,
					Now:                   now,
				}) {
					return false
				}
				jsonBodyProven = !hasNonBodyDiff
			}
		}
		evalOpts := baseOpts
		evalOpts.RecordedAt = recordedTimestampOf(rec)
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, rec, strict, diffs, evalOpts, dynamicBindingSnapshot{})
		if !ok || cand.hasClockMismatch || (!jsonBodyProven && cand.anyUnclear) {
			return false
		}
		if len(cand.pairs) > 0 {
			pairsMu.Lock()
			if pairsByMock == nil {
				pairsByMock = make(map[string][]dynamicEchoPair, 2)
			}
			pairsByMock[rec.Name] = cand.pairs
			pairsMu.Unlock()
		}
		return true
	}

	claim := func(rec *models.Mock) (*models.Mock, bool, error) {
		if rec == nil {
			return nil, false, nil
		}
		var out *models.Mock
		if claimer, ok := mockDb.(integrations.AppStartDiskClaimer); ok {
			claimed, _, refused := claimer.ClaimAppStartDiskMock(rec, unusedOnly)
			if refused || !claimed {
				return nil, false, nil
			}
			var wErr error
			out, wErr = withResponse(rec)
			if wErr != nil || out == nil {
				return nil, false, wErr
			}
		} else {
			var (
				claimed bool
				cErr    error
			)
			out, claimed, cErr = h.claim(ctx, rec, mockDb, nil, nil)
			if cErr != nil || !claimed || out == nil {
				return nil, false, cErr
			}
		}
		pairsMu.Lock()
		pairs := pairsByMock[rec.Name]
		pairsMu.Unlock()
		if len(pairs) > 0 {
			out, _ = applyDynamicEchoes(h.Logger, out, pairs)
		}
		return out, true, nil
	}

	rangeByKey := integrations.RangeAppStartByKeysFunc(mockDb, models.HTTP)
	shapeKey := "h1|" + input.method + "|" + input.url.Path

	if len(whoKeys) > 0 {
		df := integrations.DeliveredPIIMaskedFakes(mockDb)
		allowFastNoMatch := liveIsJSON && (df == nil || !df.HasAny())
		var guardKeys []string
		if allowFastNoMatch {
			guardKeys = []string{httpStartKeyGuard}
		}
		res, sErr := mocknoise.StartServe(ctx, idx, mocknoise.StartServeSpec{
			ShapeKey:             shapeKey + "|who",
			ExactKey:             exactKey,
			ExactEqual:           exactEqual,
			Keys:                 whoKeys,
			GuardKeys:            guardKeys,
			FastNoMatchWhenEmpty: allowFastNoMatch,
			LiveWHO:              liveWHO,
			RangeByKey:           rangeByKey,
			Same:                 same,
			RecWHO:               httpStartRecWHO,
			Claim:                claim,
		})
		if sErr != nil {
			return false, false, nil, sErr
		}
		if res.Hit && res.Mock != nil {
			h.noteOutsideTestServe(ctx, input, mockDb, res.Mock, headerNoise, userBodyNoise, urlNoise, false)
			return true, false, res.Mock, nil
		}
		if res.FastNoMatch {
			return false, true, nil, nil
		}
		if len(scalarKeys) == 0 {
			return false, false, nil, nil
		}
		res2, sErr2 := mocknoise.StartServe(ctx, idx, mocknoise.StartServeSpec{
			ShapeKey:   shapeKey + "|sc",
			Keys:       scalarKeys,
			LiveWHO:    liveWHO,
			RangeByKey: rangeByKey,
			Same:       same,
			RecWHO:     httpStartRecWHO,
			Claim:      claim,
		})
		if sErr2 != nil || !res2.Hit || res2.Mock == nil {
			return false, false, nil, sErr2
		}
		h.noteOutsideTestServe(ctx, input, mockDb, res2.Mock, headerNoise, userBodyNoise, urlNoise, false)
		return true, false, res2.Mock, nil
	}

	res, sErr := mocknoise.StartServe(ctx, idx, mocknoise.StartServeSpec{
		ShapeKey:   shapeKey,
		ExactKey:   exactKey,
		ExactEqual: exactEqual,
		Keys:       scalarKeys,
		LiveWHO:    liveWHO,
		RangeByKey: rangeByKey,
		Same:       same,
		RecWHO:     httpStartRecWHO,
		Claim:      claim,
	})
	if sErr != nil || !res.Hit || res.Mock == nil {
		return false, false, nil, sErr
	}
	h.noteOutsideTestServe(ctx, input, mockDb, res.Mock, headerNoise, userBodyNoise, urlNoise, false)
	return true, false, res.Mock, nil
}
