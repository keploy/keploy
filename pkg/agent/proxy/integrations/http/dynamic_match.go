package http

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// dynamicMatchCandidate pairs a candidate mock whose ONLY differences from the
// live request are excused by the shared dynamicval closed allowlist with the
// matched dynamic (recorded -> live) pairs for response echo substitution,
// ambiguity checking, and logging.
type dynamicMatchCandidate struct {
	mock    *models.Mock
	fields  []string
	recVals []string
	pairs   []dynamicEchoPair
}

type dynamicEchoPair struct {
	recorded string
	live     string
}

// dynamicValServe handles dynamic per-run HTTP/1.1 value matching strictly on
// a normal replay miss (when strictFits found zero exact matches in
// matchCascade).
//
// Invariants:
//   - Only invoked from strictServeWithDynamic (matchCascade), never from
//     exactOnly (failed variable bindings) or serveExactWorkerOnMovedRound.
//   - Pre-filters off-route and obviously non-dynamic URL/query candidates
//     before calling strictDiff (bypassed when envrewrite.Active(ctx) is set).
//   - Delegates ALL value, header, credential, cookie, timestamp, known-value,
//     header allow-list, field-name/observed-changing, exact-digest/word/
//     version, and clock-offset checks to the single shared dynamicval package
//     via integrations.DynamicValOptions.
//   - Every difference between the live request and a candidate mock MUST be a
//     value-only difference (DiffKindValueChanged) with no pattern, clock, or
//     semantic refusal reason (f.why == "").
//   - Respects --disableAutoHeaderNoise via strictNoise.disableAutoHeaderNoise
//     and never overrides strict_sigv4.go refusals on AWS4-* Authorization /
//     Proxy-Authorization or lone X-Amz-Signature query params.
//   - Applies preferFewerRedactedURLFits, preferLatestStartupBoot, and
//     ambiguousRedactedURLFits before the ambiguity check.
//   - Ambiguity guard: if more than one distinct recorded request fits via
//     dynamicval (e.g. Bearer token-A vs token-B, or two distinct customer
//     UUIDs), refuses fail-closed rather than guessing; identical repeated
//     recordings (per-test/session ConsumeReuse duplicates, or stateful
//     ConsumeCursorSaturate sequences with identical recorded requests) are
//     resolved via strictCursorPick.
//   - Absent-header evidence: records RecordServedAbsentExcused and
//     RecordExcusedAbsentHeaderNames on every served match, identical to
//     strictServeFits.
//   - Response echoes: any matched non-credential, non-timestamp dynamic
//     recorded value that also appears in the served mock's HTTPResp body or
//     headers is substituted with the live value on a fresh shallow copy of the
//     mock (never mutating the pooled mock), updating bodydigest headers,
//     MetadataBodyDigestsKey, and multi-line HeaderLineLengths cleanly.
func (h *HTTP) dynamicValServe(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	if len(pool) == 0 {
		return nil, nil, false, nil
	}
	noAutoHeader := n.disableAutoHeaderNoise || disableAutoHeaderNoiseFrom(ctx)
	hasEnvRewrites := envrewrite.Active(ctx)
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})

	var livePath string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveQuery = input.url.Query()
	}

	var candidates []dynamicMatchCandidate
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		opts := baseOpts
		opts.RecordedAt = m.Spec.ReqTimestampMock
		if !hasEnvRewrites && !mayFitDynamicURL(livePath, liveQuery, m, n, opts) {
			continue
		}
		diffs := strictDiff(ctx, input, live, m, n)
		if len(diffs) == 0 {
			continue
		}
		fields, recVals, pairs, ok := evalDynamicDiffs(ctx, diffs, opts, noAutoHeader)
		if !ok {
			continue
		}
		candidates = append(candidates, dynamicMatchCandidate{
			mock:    m,
			fields:  fields,
			recVals: recVals,
			pairs:   pairs,
		})
	}
	if len(candidates) == 0 {
		return nil, nil, false, nil
	}

	// Prefer per-test mocks over session mocks (same precedence as strictServe).
	if own != nil {
		var ownCands []dynamicMatchCandidate
		for _, c := range candidates {
			if own(c.mock) {
				ownCands = append(ownCands, c)
			}
		}
		if len(ownCands) > 0 {
			candidates = ownCands
		}
	}

	// Apply the same URL-redaction and startup-boot tie-breakers as strictServeFits.
	candByMock := make(map[*models.Mock]dynamicMatchCandidate, len(candidates))
	fits := make([]*models.Mock, len(candidates))
	for i, c := range candidates {
		fits[i] = c.mock
		candByMock[c.mock] = c
	}
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	filtered := make([]dynamicMatchCandidate, 0, len(fits))
	for _, m := range fits {
		if c, ok := candByMock[m]; ok {
			filtered = append(filtered, c)
		}
	}
	candidates = filtered
	if len(candidates) == 0 {
		return nil, nil, false, nil
	}

	// Ambiguity check: dynamic matching succeeds only if every matching
	// candidate represents the exact same recorded request (identical method,
	// destination, URL, headers, body, and dynamic field values). Multiple
	// recordings of the exact same call (ConsumeReuse duplicates or stateful
	// ConsumeCursorSaturate poll sequences) are allowed and resolved by strictCursorPick; two distinct recordings fail closed.
	if len(candidates) > 1 && !allIdenticalDynamicRecordings(candidates) {
		if h.Logger != nil {
			h.Logger.Debug("dynamicval match refused: multiple distinct HTTP recordings fit",
				zap.String("method", input.method),
				zap.Int("candidates", len(candidates)))
		}
		return nil, nil, false, nil
	}

	fits = make([]*models.Mock, len(candidates))
	candByMock = make(map[*models.Mock]dynamicMatchCandidate, len(candidates))
	for i, c := range candidates {
		fits[i] = c.mock
		candByMock[c.mock] = c
	}

	firstCand := candidates[0]
	member := func(m *models.Mock) bool {
		if _, ok := candByMock[m]; ok {
			return true
		}
		// Under exact serving, strictCursorPick also inspects already-spent
		// mocks from the staged sequence; match them against the chosen
		// recording's request identity so stateful repeat cursors advance cleanly.
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			return false
		}
		if !sameDynamicRecordedHTTPReq(m, firstCand.mock) {
			return false
		}
		opts := baseOpts
		opts.RecordedAt = m.Spec.ReqTimestampMock
		diffs := strictDiff(ctx, input, live, m, n)
		if len(diffs) == 0 {
			return false
		}
		fields, recVals, _, ok := evalDynamicDiffs(ctx, diffs, opts, noAutoHeader)
		if !ok || len(fields) != len(firstCand.fields) || len(recVals) != len(firstCand.recVals) {
			return false
		}
		for i := range fields {
			if fields[i] != firstCand.fields[i] || recVals[i] != firstCand.recVals[i] {
				return false
			}
		}
		return true
	}
	picked, commit, ans := h.strictCursorPick(fits, own, mockDb, statefulMocks, member)
	if ans != nil {
		return nil, ans, false, nil
	}
	served, claimed, err := h.claim(ctx, picked, mockDb)
	if err != nil {
		return nil, nil, false, err
	}
	if !claimed {
		return nil, nil, true, nil
	}
	recordStrictServedAbsentExcusals(ctx, picked, input, n)
	if commit != nil {
		commit()
	}

	cand := candByMock[picked]
	echoed := 0
	if len(cand.pairs) > 0 {
		served, echoed = applyDynamicEchoes(h.Logger, served, cand.pairs)
	}
	if h.Logger != nil {
		h.Logger.Info("matched HTTP mock via dynamic per-run values",
			zap.String("mock", served.Name),
			zap.Strings("fields", cand.fields),
			zap.Int("echoedValues", echoed))
	}
	return served, nil, false, nil
}

// mayFitDynamicURL quickly rejects off-route mocks and mocks with obviously
// non-dynamic query differences before invoking strictDiff so large pools do
// not scan unrelated recordings on a miss.
func mayFitDynamicURL(livePath string, liveQuery url.Values, m *models.Mock, n strictNoise, opts dynamicval.Options) bool {
	if learnsURL(m) || len(n.url) > 0 {
		return true
	}
	recPath, recQuery := recordedStrictURL(m)
	if recPath != livePath {
		if _, ok := matchDynamicPathSegments(context.Background(), recPath, livePath, opts); !ok {
			return false
		}
	}
	if len(recQuery) == 0 && len(liveQuery) == 0 {
		return true
	}
	if _, sigV4 := recQuery["X-Amz-Algorithm"]; sigV4 {
		return true
	}
	for k, rvals := range recQuery {
		if isKeployQueryKey(k) {
			continue
		}
		lvals, ok := liveQuery[k]
		if !ok {
			return false
		}
		if len(rvals) == 1 && len(lvals) == 1 && rvals[0] != lvals[0] {
			if strings.EqualFold(k, "x-amz-signature") {
				return false
			}
			if kind, ok := dynamicval.MatchFieldValue("query."+k, rvals[0], lvals[0], opts); !ok || kind == dynamicval.KindNone {
				return false
			}
		}
	}
	for k := range liveQuery {
		if isKeployQueryKey(k) {
			continue
		}
		if _, ok := recQuery[k]; !ok {
			return false
		}
	}
	return true
}

func isKeployQueryKey(k string) bool {
	return strings.HasPrefix(strings.ToLower(k), "keploy")
}

// shouldEchoDynamicKind reports whether a matched dynamic value of kind at
// fieldPath is eligible for response echo substitution. Timestamps, JWTs,
// credential headers, and credential-named fields are never blindly echoed
// into response bodies or headers.
func shouldEchoDynamicKind(fieldPath string, kind dynamicval.Kind) bool {
	switch kind {
	case dynamicval.KindNone,
		dynamicval.KindTimestamp,
		dynamicval.KindCredentialHeader,
		dynamicval.KindJWT:
		return false
	}
	return !dynamicval.IsCredentialFieldName(fieldPath)
}

// evalDynamicDiffs reports whether every field difference in diffs is a
// value-only difference excused by the shared dynamicval allowlist. Returns
// matched field paths, their recorded values (for ambiguity comparison), and
// (recorded -> live) pairs eligible for response echo substitution.
func evalDynamicDiffs(ctx context.Context, diffs []strictField, opts dynamicval.Options, noAutoHeader bool) ([]string, []string, []dynamicEchoPair, bool) {
	fields := make([]string, 0, len(diffs))
	recVals := make([]string, 0, len(diffs))
	var pairs []dynamicEchoPair
	seenPair := make(map[string]bool)

	addPair := func(recVal, liveVal string) {
		if recVal == "" || liveVal == "" || recVal == liveVal {
			return
		}
		key := recVal + "\x00" + liveVal
		if !seenPair[key] {
			seenPair[key] = true
			pairs = append(pairs, dynamicEchoPair{recorded: recVal, live: liveVal})
		}
	}

	for _, f := range diffs {
		// Never bypass user keploy.yml pattern refusals, learned clock
		// refusals, semantic/JWT claim refusals (f.why != ""), missing/extra
		// headers or keys, or type changes.
		if f.pattern != nil || f.clock || f.why != "" || f.diff.Kind != models.DiffKindValueChanged {
			return nil, nil, nil, false
		}
		path := f.diff.Path
		if path == "method" || path == "destination" || path == "host" || path == "container" {
			return nil, nil, nil, false
		}
		recVal, liveVal := f.diff.Expected, f.diff.Actual
		if recVal == "" && liveVal == "" {
			recVal, liveVal = f.rawExpected, f.rawActual
		}
		if recVal == "" || liveVal == "" || recVal == liveVal {
			return nil, nil, nil, false
		}

		switch {
		case path == "path":
			segPairs, ok := matchDynamicPathSegments(ctx, recVal, liveVal, opts)
			if !ok {
				return nil, nil, nil, false
			}
			for _, sp := range segPairs {
				addPair(sp.recorded, sp.live)
			}
			fields = append(fields, path)
			recVals = append(recVals, recVal)

		case strings.HasPrefix(path, "header."):
			if noAutoHeader {
				return nil, nil, nil, false
			}
			hdrName := strings.TrimPrefix(path, "header.")
			// AWS SigV4 Authorization / Proxy-Authorization headers are
			// structurally parsed by strict_sigv4.go during strictDiff; if one
			// still differed, it failed strict SigV4 validation.
			if (strings.EqualFold(hdrName, "authorization") || strings.EqualFold(hdrName, "proxy-authorization")) &&
				(isAWSSigV4Scheme(recVal) || isAWSSigV4Scheme(liveVal)) {
				return nil, nil, nil, false
			}
			kind, ok := dynamicval.MatchHeader(hdrName, recVal, liveVal, opts)
			if !ok || kind == dynamicval.KindNone {
				return nil, nil, nil, false
			}
			if shouldEchoDynamicKind(hdrName, kind) {
				addPair(recVal, liveVal)
			}
			fields = append(fields, path)
			recVals = append(recVals, recVal)

		case strings.HasPrefix(path, "query."), strings.HasPrefix(path, "body."), path == "body":
			if strings.EqualFold(path, "query.x-amz-signature") {
				return nil, nil, nil, false
			}
			kind, ok := dynamicval.MatchFieldValue(path, recVal, liveVal, opts)
			if !ok || kind == dynamicval.KindNone {
				return nil, nil, nil, false
			}
			if shouldEchoDynamicKind(path, kind) {
				addPair(recVal, liveVal)
			}
			fields = append(fields, path)
			recVals = append(recVals, recVal)

		default:
			return nil, nil, nil, false
		}
	}
	if len(fields) == 0 {
		return nil, nil, nil, false
	}
	return fields, recVals, pairs, true
}

func isAWSSigV4Scheme(v string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(v)), "AWS4-")
}

func matchDynamicPathSegments(ctx context.Context, recPath, livePath string, opts dynamicval.Options) ([]dynamicEchoPair, bool) {
	recSegs := strings.Split(recPath, "/")
	liveSegs := strings.Split(livePath, "/")
	if len(recSegs) != len(liveSegs) {
		return nil, false
	}
	var pairs []dynamicEchoPair
	matchedAny := false
	for i := range recSegs {
		if recSegs[i] == liveSegs[i] {
			continue
		}
		if recSegs[i] == "" || liveSegs[i] == "" {
			return nil, false
		}
		if _, envOK := envrewrite.MatchValue(ctx, recSegs[i], liveSegs[i]); envOK {
			continue
		}
		kind, ok := dynamicval.MatchFieldValue("path", recSegs[i], liveSegs[i], opts)
		if !ok || kind == dynamicval.KindNone {
			return nil, false
		}
		matchedAny = true
		if shouldEchoDynamicKind("path", kind) {
			pairs = append(pairs, dynamicEchoPair{recorded: recSegs[i], live: liveSegs[i]})
		}
	}
	return pairs, matchedAny
}

// applyDynamicEchoes returns a fresh copy of served with any matched dynamic
// recorded values that appear in HTTPResp.Body or HTTPResp.Header substituted
// with their live counterparts. The original pooled mock is never mutated.
func applyDynamicEchoes(logger *zap.Logger, served *models.Mock, pairs []dynamicEchoPair) (*models.Mock, int) {
	if served == nil || served.Spec.HTTPResp == nil || len(pairs) == 0 {
		return served, 0
	}
	resp := served.Spec.HTTPResp
	// Apply longest recorded tokens first in a single simultaneous pass via
	// strings.NewReplacer so shorter substrings cannot corrupt longer prefixed
	// IDs and newly substituted live values are never substituted a second time.
	sortedPairs := make([]dynamicEchoPair, 0, len(pairs))
	for _, p := range pairs {
		if p.recorded == "" || p.live == "" || p.recorded == p.live {
			continue
		}
		sortedPairs = append(sortedPairs, p)
	}
	if len(sortedPairs) == 0 {
		return served, 0
	}
	sort.SliceStable(sortedPairs, func(i, j int) bool {
		return len(sortedPairs[i].recorded) > len(sortedPairs[j].recorded)
	})
	oldNew := make([]string, 0, len(sortedPairs)*2)
	for _, p := range sortedPairs {
		oldNew = append(oldNew, p.recorded, p.live)
	}
	replacer := strings.NewReplacer(oldNew...)

	newBody := replacer.Replace(resp.Body)
	var newHeader map[string]string
	var newLineLengths models.HeaderLineLengths
	changedHeaders := make(map[string]bool)
	for hk, hv := range resp.Header {
		replaced, updatedLens := replaceHeaderPreservingLineLengths(hv, resp.HeaderLineLengths[hk], replacer)
		if replaced != hv {
			if newHeader == nil {
				newHeader = maps.Clone(resp.Header)
			}
			newHeader[hk] = replaced
			changedHeaders[strings.ToLower(hk)] = true
			if updatedLens != nil {
				if newLineLengths == nil {
					newLineLengths = cloneHeaderLineLengths(resp.HeaderLineLengths)
				}
				newLineLengths[hk] = updatedLens
			}
		}
	}
	echoed := 0
	for _, p := range sortedPairs {
		if strings.Contains(resp.Body, p.recorded) {
			echoed++
			continue
		}
		for _, hv := range resp.Header {
			if strings.Contains(hv, p.recorded) {
				echoed++
				break
			}
		}
	}
	if newBody == resp.Body && len(changedHeaders) == 0 {
		return served, 0
	}

	if newHeader == nil {
		newHeader = maps.Clone(resp.Header)
	}
	note := served.Spec.Metadata[models.MetadataBodyDigestsKey]
	if newBody != resp.Body {
		for k, v := range resp.Header {
			lk := strings.ToLower(k)
			if changedHeaders[lk] || !bodydigest.IsHeader(lk) {
				continue
			}
			if of, ok := bodydigest.Form(lk, v, resp.Body); ok {
				newHeader[k] = of(newBody)
				continue
			}
			if bodydigest.Noted(note, lk) {
				continue
			}
			if logger != nil {
				logger.Debug("dynamic echo changed response body; digest header left as recorded",
					zap.String("mock", served.Name), zap.String("header", k))
			}
		}
	}

	out := served.ShallowCopy()
	rc := *resp
	rc.Body = newBody
	rc.Header = newHeader
	if newLineLengths != nil {
		rc.HeaderLineLengths = newLineLengths
	}
	out.Spec.HTTPResp = &rc
	// If an echoed value modified a recorded body-digest header (e.g. ETag),
	// remove it from MetadataBodyDigestsKey so serialization does not overwrite
	// the echoed header value.
	if trimmed := bodydigest.Without(note, changedHeaders); trimmed != note {
		meta := make(map[string]string, len(served.Spec.Metadata))
		for k, v := range served.Spec.Metadata {
			meta[k] = v
		}
		if trimmed == "" {
			delete(meta, models.MetadataBodyDigestsKey)
		} else {
			meta[models.MetadataBodyDigestsKey] = trimmed
		}
		out.Spec.Metadata = meta
	}
	return out, echoed
}

func replaceHeaderPreservingLineLengths(val string, lengths []int, replacer *strings.Replacer) (string, []int) {
	if len(lengths) < 2 {
		return replacer.Replace(val), nil
	}
	lines, ok := splitRecordedHeaderLines(val, lengths)
	if !ok {
		return replacer.Replace(val), nil
	}
	newLens := make([]int, len(lines))
	changed := false
	for i, line := range lines {
		rep := replacer.Replace(line)
		if rep != line {
			changed = true
		}
		lines[i] = rep
		newLens[i] = len(rep)
	}
	if !changed {
		return val, nil
	}
	return strings.Join(lines, ","), newLens
}

func splitRecordedHeaderLines(value string, lengths []int) ([]string, bool) {
	if len(lengths) < 2 {
		return nil, false
	}
	lines := make([]string, 0, len(lengths))
	pos := 0
	for i, n := range lengths {
		if n < 0 || n > len(value)-pos {
			return nil, false
		}
		lines = append(lines, value[pos:pos+n])
		pos += n
		if i == len(lengths)-1 {
			break
		}
		if pos >= len(value) || value[pos] != ',' {
			return nil, false
		}
		pos++
	}
	if pos != len(value) {
		return nil, false
	}
	return lines, true
}

func cloneHeaderLineLengths(src models.HeaderLineLengths) models.HeaderLineLengths {
	if src == nil {
		return nil
	}
	out := make(models.HeaderLineLengths, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}
	return out
}

func allIdenticalDynamicRecordings(cands []dynamicMatchCandidate) bool {
	if len(cands) <= 1 {
		return true
	}
	first := cands[0]
	if first.mock == nil || first.mock.Spec.HTTPReq == nil {
		return false
	}
	for _, c := range cands[1:] {
		if c.mock == nil || c.mock.Spec.HTTPReq == nil {
			return false
		}
		if !sameDynamicRecordedHTTPReq(c.mock, first.mock) {
			return false
		}
		// Also require every candidate to carry the exact same recorded values
		// on the matched dynamic fields.
		if len(c.fields) != len(first.fields) || len(c.recVals) != len(first.recVals) {
			return false
		}
		for i := range c.fields {
			if c.fields[i] != first.fields[i] || c.recVals[i] != first.recVals[i] {
				return false
			}
		}
	}
	return true
}

// sameDynamicRecordedHTTPReq reports whether two recorded HTTP mocks represent
// the exact same recorded request (method, destination, path, query, headers,
// and body), regardless of Consume policy (ConsumeReuse or
// ConsumeCursorSaturate) and regardless of whether responses differ or are
// spilled to disk.
func sameDynamicRecordedHTTPReq(a, b *models.Mock) bool {
	if a == nil || b == nil || a.Spec.HTTPReq == nil || b.Spec.HTTPReq == nil {
		return false
	}
	ra, rb := a.Spec.HTTPReq, b.Spec.HTTPReq
	if ra.Method != rb.Method {
		return false
	}
	if recordedDestination(a) != recordedDestination(b) {
		return false
	}
	pa, qa := recordedStrictURL(a)
	pb, qb := recordedStrictURL(b)
	if pa != pb || len(qa) != len(qb) {
		return false
	}
	for k, va := range qa {
		vb, ok := qb[k]
		if !ok || !slices.Equal(va, vb) {
			return false
		}
	}
	if ra.EffectiveBody() != rb.EffectiveBody() {
		return false
	}
	if len(ra.Header) != len(rb.Header) {
		return false
	}
	// Compare lowercased header keys so capitalization differences never create
	// false mismatches, while any value or key difference fails closed.
	ha := make(map[string]string, len(ra.Header))
	for k, v := range ra.Header {
		ha[strings.ToLower(k)] = v
	}
	if len(ha) != len(rb.Header) {
		return false
	}
	for k, v := range rb.Header {
		av, ok := ha[strings.ToLower(k)]
		if !ok || av != v {
			return false
		}
	}
	return true
}
