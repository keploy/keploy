package http

import (
	"context"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

// bodyFieldsDiffering names, sorted, the request-body fields ("body.ts") at
// which live, the call's body, differs from x's, as sameCallBodies compares
// them, a field only the call holds among them: marking each as
// request-body noise makes x the call's own recording. None where the
// bodies have no fields to compare (neither JSON nor a form), or are not
// the same kind of JSON document.
func (h *HTTP) bodyFieldsDiffering(x *models.Mock, live *mocknoise.JSONBody, userBodyNoise map[string][]string) []string {
	recorded, ok := h.ownBodies.read(x)
	return bodyFieldsOf(mocknoise.SameCallDrift(httpNoiseAdapter{}, x, recorded.json(), ok, live, userBodyNoise))
}

// bodyFieldsOf names, sorted, the request-body fields of drift
// (SameCallDrift's), the whole body ("body") not among them.
func bodyFieldsOf(drift map[string][]string) []string {
	var out []string
	for p := range drift {
		if strings.HasPrefix(p, "body.") {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// collectWinningExcusals computes the deterministic outgoing header and
// non-header field ("path", "query.<name>", "body") env-rewrite excusals for
// the single winning mock x (pure read; zero side effects). Called once after
// the winning mock has been selected so rejected candidate mocks never emit
// AnswerHeaderExcused reports.
func (h *HTTP) collectWinningExcusals(ctx context.Context, input *req, x *models.Mock, headerNoise, bodyNoise map[string][]string, urlNoise []string, mockDb integrations.MockMemDb, strictMode bool) ([]envrewrite.HeaderExcusal, []envrewrite.FieldExcusal) {
	if !envrewrite.Active(ctx) || input == nil || x == nil || x.Spec.HTTPReq == nil {
		return nil, nil
	}
	livePath := ""
	var liveQuery url.Values
	if input.url != nil {
		livePath, liveQuery = input.url.Path, input.url.Query()
	}
	absentVerdict := integrations.AbsentVerdictFor(mockDb, x)
	absentNames := integrations.AbsentNamesFor(mockDb)
	absentBucket := absentHeaderBucketFrom(ctx)
	host := liveHost(input)
	if strictMode {
		n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(mockDb).withAbsentBucket(absentBucket)
		k := newStrictKnown(x, n, nil)
		k.envCtx = ctx
		recPath, recQuery := recordedStrictURL(x)
		_, pathExc := k.pathDiffsWithExcusals(recPath, livePath)
		_, queryExc := k.queryDiffsWithExcusals(recQuery, liveQuery)
		_, hdrExc := k.headerDiffsWithExcusalsVerdict(x.Spec.HTTPReq.Header, input.header, input.sentBody(), absentVerdict, host)
		_, bodyExc := k.bodyDiffsWithExcusals(x.Spec.HTTPReq, input)
		var fieldExc []envrewrite.FieldExcusal
		fieldExc = append(fieldExc, pathExc...)
		fieldExc = append(fieldExc, queryExc...)
		fieldExc = append(fieldExc, bodyExc...)
		return hdrExc, fieldExc
	}
	_, hdrExc := h.headersContainKeysWithAbsentCtx(ctx, x.Spec.HTTPReq.Header, input.header, headerNoise, x.Spec.Metadata, absentVerdict, absentNames, absentBucket, host)
	var fieldExc []envrewrite.FieldExcusal
	if pathExc, ok := h.collectLaxPathExcusal(ctx, x.Spec.HTTPReq.URL, livePath, urlNoise); ok {
		fieldExc = append(fieldExc, pathExc)
	}
	fieldExc = append(fieldExc, h.collectLaxQueryExcusals(ctx, x.Spec.HTTPReq.URLParams, liveQuery, urlNoise)...)
	fieldExc = append(fieldExc, h.collectLaxBodyExcusals(ctx, x.Spec.HTTPReq.EffectiveBody(), input.body)...)
	return hdrExc, fieldExc
}

func (h *HTTP) collectLaxPathExcusal(ctx context.Context, mockURL, livePath string, urlNoise []string) (envrewrite.FieldExcusal, bool) {
	mockPath, ok := recordedURLPath(mockURL)
	if !ok || mockPath == livePath {
		return envrewrite.FieldExcusal{}, false
	}
	if len(urlNoise) > 0 {
		noiseRes := compileURLNoise(h.Logger, urlNoise)
		if maskURLNoise(mockPath, noiseRes) == maskURLNoise(livePath, noiseRes) {
			return envrewrite.FieldExcusal{}, false
		}
	}
	if keys, matched := envrewrite.MatchValue(ctx, mockPath, livePath); matched {
		return envrewrite.SubstitutedFieldExcusal("path", keys), true
	}
	return envrewrite.FieldExcusal{}, false
}

func (h *HTTP) collectLaxQueryExcusals(ctx context.Context, mockParams map[string]string, liveQuery url.Values, urlNoise []string) []envrewrite.FieldExcusal {
	if len(mockParams) == 0 {
		return nil
	}
	var (
		excusals      []envrewrite.FieldExcusal
		noiseRes      []*regexp.Regexp
		noiseCompiled bool
	)
	for _, key := range slices.Sorted(maps.Keys(mockParams)) {
		if strings.HasPrefix(strings.ToLower(key), "keploy") {
			continue
		}
		recorded := mockParams[key]
		liveVals, exists := liveQuery[key]
		if !exists {
			if keys, emptied := envrewrite.MatchEmptied(ctx, recorded); emptied {
				excusals = append(excusals, envrewrite.EmptiedFieldExcusal("query."+key, keys))
			}
			continue
		}
		actual := strings.Join(liveVals, ", ")
		if recorded == actual {
			continue
		}
		if !noiseCompiled {
			noiseRes, noiseCompiled = compileURLNoise(h.Logger, urlNoise), true
		}
		recVals := strings.Split(recorded, ", ")
		if len(recVals) == len(liveVals) && slices.Equal(maskAndSort(recVals, noiseRes), maskAndSort(liveVals, noiseRes)) {
			continue
		}
		if keys, matched := envrewrite.MatchValue(ctx, recorded, actual); matched {
			excusals = append(excusals, envrewrite.SubstitutedFieldExcusal("query."+key, keys))
			continue
		}
		if len(recVals) != len(liveVals) {
			continue
		}
		rv, av := maskAndSort(recVals, noiseRes), maskAndSort(liveVals, noiseRes)
		var memberKeys []string
		for i := range rv {
			if rv[i] == av[i] {
				continue
			}
			if keys, matched := envrewrite.MatchValue(ctx, rv[i], av[i]); matched {
				memberKeys = append(memberKeys, keys...)
			}
		}
		if len(memberKeys) > 0 {
			excusals = append(excusals, envrewrite.SubstitutedFieldExcusal("query."+key, memberKeys))
		}
	}
	return excusals
}

func (h *HTTP) collectLaxBodyExcusals(ctx context.Context, mockBody string, liveBody []byte) []envrewrite.FieldExcusal {
	liveBodyStr := string(liveBody)
	if mockBody == liveBodyStr {
		return nil
	}
	if pkg.IsJSON(liveBody) && pkg.IsJSON([]byte(mockBody)) {
		rv, rok := decodeJSONDoc([]byte(mockBody))
		lv, lok := decodeJSONDoc(liveBody)
		var track bodyEnvTracker
		if rok && lok {
			if !collectJSONEnvKeys(ctx, rv, lv, &track) {
				return nil // semantically identical JSON (e.g., key order or whitespace)
			}
		}
		if !envrewrite.MatchJSONBody(ctx, []byte(mockBody), liveBody) {
			return nil
		}
		if !track.empty() {
			return track.excusals()
		}
		if keys, matched := envrewrite.MatchValue(ctx, mockBody, liveBodyStr); matched {
			return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("body", keys)}
		}
		return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("body", nil)}
	}
	if keys, matched := envrewrite.MatchValue(ctx, mockBody, liveBodyStr); matched {
		return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("body", keys)}
	}
	return nil
}

func collectJSONEnvKeys(ctx context.Context, r, l interface{}, track *bodyEnvTracker) (differs bool) {
	if jsonKind(r) != jsonKind(l) {
		if l == nil {
			if rs, ok := r.(string); ok {
				if keys, matched := envrewrite.MatchEmptied(ctx, rs); matched {
					track.addEmp(keys)
				}
			}
		}
		return true
	}
	switch rv := r.(type) {
	case map[string]interface{}:
		lv := l.(map[string]interface{})
		for _, key := range slices.Sorted(maps.Keys(rv)) {
			rc := rv[key]
			lc, inLive := lv[key]
			if !inLive {
				differs = true
				if rs, ok := rc.(string); ok {
					if keys, matched := envrewrite.MatchEmptied(ctx, rs); matched {
						track.addEmp(keys)
					}
				}
				continue
			}
			if collectJSONEnvKeys(ctx, rc, lc, track) {
				differs = true
			}
		}
		for key := range lv {
			if _, inRec := rv[key]; !inRec {
				differs = true
			}
		}
		return differs
	case []interface{}:
		lv := l.([]interface{})
		if len(rv) != len(lv) {
			return true
		}
		for i := range rv {
			if collectJSONEnvKeys(ctx, rv[i], lv[i], track) {
				differs = true
			}
		}
		return differs
	default:
		if sameScalar(r, l) {
			return false
		}
		rs, okR := r.(string)
		ls, okL := l.(string)
		if okR && okL {
			if keys, matched := envrewrite.MatchValue(ctx, rs, ls); matched {
				track.addSub(keys)
			}
		}
		return true
	}
}

// reportFieldExcusals reports the winning mock's deterministically excused
// outgoing request header and non-header field differences via
// models.ReportAnswer, stamped with the call's round (integrations.StampMark).
// Never includes raw request or env values.
func reportFieldExcusals(ctx context.Context, input *req, x *models.Mock, headerExcusals []envrewrite.HeaderExcusal, fieldExcusals []envrewrite.FieldExcusal, call integrations.CallRound) {
	if (len(headerExcusals) == 0 && len(fieldExcusals) == 0) || input == nil || x == nil || x.Spec.HTTPReq == nil {
		return
	}
	path, dest := "/", input.header.Get("Host")
	if input.url != nil {
		if escaped := input.url.EscapedPath(); escaped != "" {
			path = escaped
		}
		if dest == "" {
			dest = input.url.Host
		}
	}
	liveCall := placesOf(x).summary(input.method, path)
	r := envrewrite.BuildFieldExcusalReport(mismatch.ProtocolHTTP, liveCall, dest, x.Name, headerExcusals, fieldExcusals)
	if r == nil {
		return
	}
	r.PathTag = models.URLPathTag(ctx, input.method, input.url)
	integrations.StampMark(r, call)
	models.ReportAnswer(ctx, r)
}

// reportHeaderAbsentTolerated emits an uncounted AnswerHeaderAbsentTolerated
// report via models.ReportAnswer naming each tolerated absent recorded header
// key as "header.<k>" (names only, never values), stamped with call.
func reportHeaderAbsentTolerated(ctx context.Context, input *req, x *models.Mock, toleratedKeys []string, call integrations.CallRound) {
	if len(toleratedKeys) == 0 || input == nil || x == nil || x.Spec.HTTPReq == nil {
		return
	}
	path, dest := "/", input.header.Get("Host")
	if input.url != nil {
		if escaped := input.url.EscapedPath(); escaped != "" {
			path = escaped
		}
		if dest == "" {
			dest = input.url.Host
		}
	}
	liveCall := placesOf(x).summary(input.method, path)
	r := mismatch.NewReport(mismatch.ProtocolHTTP, liveCall).WithDestination(dest).Build()
	r.Operation = models.HTTPOperationLabel(liveRequest(nil, input))
	r.Answer = models.AnswerHeaderAbsentTolerated
	r.ClosestMock = x.Name
	r.PathTag = models.URLPathTag(ctx, input.method, input.url)
	differs := make([]string, len(toleratedKeys))
	for i, k := range toleratedKeys {
		differs[i] = "header." + k
	}
	r.Differs = differs
	r.Diff = liveCall + " was answered with " + x.Name + " by tolerating absent header keys (" + strings.Join(differs, ", ") + ")"
	integrations.StampMark(r, call)
	models.ReportAnswer(ctx, r)
}
