package http

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// errLearnServeRefused signals that mocknoise.LearnServe returned a hard safety
// refusal (LearnServeRefuse), so callers must refuse immediately without
// falling through to fallback or guessing doors.
var errLearnServeRefused = errors.New("http learn serve refused")

// isHTTPMaskedOrRedactedLiteral reports whether val carries an explicit
// redaction/encryption/mask sentinel that learned ReqBodyNoise must never learn
// onto or bypass.
func isHTTPMaskedOrRedactedLiteral(val string) bool {
	if val == "" {
		return false
	}
	t := strings.TrimSpace(val)
	return strings.Contains(val, "[REDACTED]") ||
		strings.Contains(val, "KEPLOY_REDACTED") ||
		strings.HasPrefix(t, "ENC:") ||
		authid.IsMasked(val)
}

// isHTTPMaskedOrRedactedForNoiseMeta reports whether (meta, fieldPath, recVal)
// is a masked, encrypted, redacted, or PII-masked place that learned
// ReqBodyNoise must never learn onto or bypass during replay.
func isHTTPMaskedOrRedactedForNoiseMeta(meta map[string]string, fieldPath, recVal string) bool {
	if isHTTPMaskedOrRedactedLiteral(recVal) {
		return true
	}
	if len(meta) > 0 && meta[piiMetadataKey] != "" {
		tmp := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{Metadata: meta}}
		if rpm := mocknoise.NewRequestPlaceMatcher(tmp); rpm != nil && rpm.IsPlaceMasked(httpRule5FieldKey(fieldPath), recVal) {
			return true
		}
	}
	return false
}

func anyFormValRedactedLiteral(vals []string) bool {
	for _, v := range vals {
		if isHTTPMaskedOrRedactedLiteral(v) {
			return true
		}
	}
	return false
}

// isHTTPMaskedOrRedactedForNoise reports whether (m, fieldPath, recVal) is a
// masked, encrypted, redacted, or PII-masked place that learned ReqBodyNoise
// must never learn onto or bypass during replay.
func isHTTPMaskedOrRedactedForNoise(m *models.Mock, fieldPath, recVal string) bool {
	if m == nil {
		return isHTTPMaskedOrRedactedLiteral(recVal)
	}
	return isHTTPMaskedOrRedactedForNoiseMeta(m.Spec.Metadata, fieldPath, recVal)
}

// isHTTPMockObfuscatedOrPIIMasked reports whether (m, fieldPath, recVal) is
// explicitly covered by m.Noise (obfuscation patterns) or keployPIIFields
// metadata (so it is already handled by masking and must not be learned into
// ReqBodyNoise, while bare un-obfuscated [REDACTED]/ENC: literals stay refused).
func isHTTPMockObfuscatedOrPIIMasked(m *models.Mock, fieldPath, recVal string) bool {
	if m == nil {
		return false
	}
	if len(m.Noise) > 0 {
		if nc := util.NewNoiseChecker(m.Noise); nc != nil && (nc.IsNoisy(recVal) || nc.IsNoisyWithin(recVal)) {
			return true
		}
	}
	if mockMadeWithPIIMasking(m) {
		field := httpRule5FieldKey(fieldPath)
		if rpm := mocknoise.NewRequestPlaceMatcher(m); rpm != nil && rpm.IsPlaceMasked(field, recVal) {
			return true
		}
	}
	return false
}

// guardHTTPLearnMatchNoise enforces the shared learn-guard invariants on every
// learn.KindNoise field produced by learnMatchIn before any ReqBodyNoise mark
// is persisted:
//   - refuses WHO / entity / credential / structural field names (including
//     list paths like items[0].customer_id and headers like x-tenant-id),
//   - refuses masked / [REDACTED] / ENC: / keployPIIFields / Mock.Noise places,
//   - refuses values carrying Step 1 inbound origin (either from
//     InboundOriginReader KnownSet or from tracker Given client requests),
//   - refuses values already recorded on another recording in the set.
func guardHTTPLearnMatchNoise(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	learned []learn.Learned,
	earlier []learn.Earlier,
	noise map[string][]string,
	mockNoiseDetection bool,
) string {
	if len(noise) == 0 {
		return ""
	}
	byPath := make(map[string]learn.Learned, len(learned))
	for _, l := range learned {
		if l.Recorded.Path != "" {
			byPath[l.Recorded.Path] = l
		}
	}
	baseOpts, _, inboundIdx := httpDynamicValOptions(mockDb)
	if inboundIdx == nil && mockDb != nil {
		inboundIdx, _ = integrations.InboundOriginOf(mockDb)
	}

	// Collect Step 1 inbound values from tracker Given client requests so an
	// unchanged inbound value echoed into an outgoing field that drifted is
	// never learned as noise.
	var givenVals map[string]struct{}
	for _, e := range earlier {
		if !e.Given {
			continue
		}
		for _, s := range e.Seen {
			if givenVals == nil {
				givenVals = make(map[string]struct{}, len(e.Seen)*2)
			}
			if v := strings.TrimSpace(s.Leaf.Value); v != "" {
				givenVals[v] = struct{}{}
				givenVals[strings.ToLower(v)] = struct{}{}
			}
			if v := strings.TrimSpace(s.Live); v != "" {
				givenVals[v] = struct{}{}
				givenVals[strings.ToLower(v)] = struct{}{}
			}
		}
	}
	hasInboundVal := func(fieldPath, val string) bool {
		t := strings.TrimSpace(val)
		if t == "" {
			return false
		}
		low := strings.ToLower(t)
		if givenVals != nil {
			if _, ok := givenVals[t]; ok {
				return true
			}
			if _, ok := givenVals[low]; ok {
				return true
			}
		}
		if inboundIdx != nil {
			leaf := fieldPath
			if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
				leaf = leaf[dot+1:]
			}
			for _, f := range []string{t, low} {
				if inboundIdx.FromOutside(f) || inboundIdx.HasAnyInboundFieldValue(f) ||
					inboundIdx.HasInboundFieldValue(fieldPath, f) ||
					(leaf != "" && leaf != fieldPath && inboundIdx.HasInboundFieldValue(leaf, f)) {
					return true
				}
			}
		}
		return false
	}

	for path := range noise {
		if mockNoiseDetection {
			if mocknoise.IsForbiddenLearnFieldForKind(models.HTTP, path) || isNoiseLearnBlockedKey(path) {
				return "cannot learn noise on protected identity or routing field " + path
			}
		}
		l, ok := byPath[path]
		if !ok {
			continue
		}
		recVal := l.Recorded.Value
		liveVal := l.Live.Value
		if isHTTPMaskedOrRedactedForNoise(m, path, recVal) || httpUnclearValueIsMaskedOrRedacted(m, path, recVal, liveVal) {
			return "cannot learn noise on masked or redacted field " + path
		}
		if hasInboundVal(path, recVal) || hasInboundVal(path, liveVal) {
			return "cannot learn noise on field " + path + " carrying an inbound request value"
		}
		if baseOpts.IsKnownRecordedValue != nil && liveVal != "" && baseOpts.IsKnownRecordedValue(liveVal) {
			return "cannot learn noise on field " + path + " carrying a value recorded on another call"
		}
	}
	return ""
}

func safeHTTPWindowSnapshot(mockDb integrations.MockMemDb) (snap models.WindowSnapshot, ok bool) {
	if mockDb == nil {
		return models.WindowSnapshot{}, false
	}
	ws, has := mockDb.(interface{ WindowSnapshot() models.WindowSnapshot })
	if !has {
		return models.WindowSnapshot{}, false
	}
	defer func() {
		if recover() != nil {
			snap = models.WindowSnapshot{}
			ok = false
		}
	}()
	return ws.WindowSnapshot(), true
}

// resolveHTTPLearnScope classifies the active replay position into one of the
// three shared mocknoise.LearnScope buckets (startup before first test, inside
// an open test, or in a pause between tests).
func resolveHTTPLearnScope(ctx context.Context, mockDb integrations.MockMemDb) mocknoise.LearnScope {
	if isHTTPBeforeFirstTest(mockDb) {
		return mocknoise.ScopeBeforeFirstTest
	}
	if snap, ok := safeHTTPWindowSnapshot(mockDb); ok {
		if !snap.Active && !snap.FirstTestFired {
			return mocknoise.ScopeBeforeFirstTest
		}
		if !snap.Active && snap.FirstTestFired {
			return mocknoise.ScopePresentPause
		}
	}
	if isOutsideOpenTestForNoiseLearn(ctx, mockDb) || integrations.IsOutsideTest(mockDb) {
		return mocknoise.ScopePresentPause
	}
	return mocknoise.ScopeOpenTest
}

func (idx *sameRouteFieldIndex) hasValInOtherMock(chosenName, val string) bool {
	if idx == nil || val == "" {
		return false
	}
	hasChosen := chosenName != ""
	var chosenHash uint64
	if hasChosen {
		chosenHash = hashRouteKey(chosenName)
	}
	checkKey := func(valKey string) bool {
		vh := hashRouteKey(valKey)
		for _, byVal := range idx.values {
			if owner, found := byVal[vh]; found {
				if owner.multiple || !hasChosen || owner.onlyMockHash != chosenHash {
					return true
				}
			}
		}
		return false
	}
	if valKey, ok := normRouteScalarKey(val); ok && checkKey(valKey) {
		return true
	}
	if ownerKey, ok := normRouteOwnerScalarKey(val); ok && checkKey(ownerKey) {
		return true
	}
	return false
}

func isUserConfiguredBodyNoiseField(n strictNoise, path string) bool {
	if n.body.Empty() && len(n.userBodyNoiseRaw) == 0 {
		return false
	}
	bare := strings.TrimPrefix(path, "body.")
	candidates := []string{bare, path}
	if unesc, err := url.QueryUnescape(bare); err == nil && unesc != bare {
		candidates = append(candidates, unesc, "body."+unesc)
	}
	if !n.body.Empty() {
		for _, c := range candidates {
			if _, _, ok := n.body.Entry(c); ok {
				return true
			}
		}
	}
	if len(n.userBodyNoiseRaw) > 0 {
		for _, c := range candidates {
			if _, ok := n.userBodyNoiseRaw[c]; ok {
				return true
			}
		}
	}
	return false
}

// isHTTPWhoEntityField reports whether path names a customer/tenant/entity WHO
// field (as distinct from request/trace/correlation IDs) whose VerdictDifferent
// mismatch must never be rescued by an unstamped per-mock ReqBodyNoise mark.
// It delegates to mocknoise.IsWHOField (excluding bare sibling "email"/"emails"
// with no WHO ancestor segment so Rule 5 governs sibling email marks, and
// preserving non-index form bracket keys like "user[id]").
func isHTTPWhoEntityField(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	// Preserve non-numeric form bracket keys (e.g. "body.user[id]") where the
	// bracketed token is a sub-key rather than an array index.
	if br := strings.IndexByte(lower, '['); br >= 0 {
		if end := strings.IndexByte(lower[br+1:], ']'); end >= 0 {
			inner := lower[br+1 : br+1+end]
			isIdx := inner == "" || inner == "*"
			if !isIdx {
				isIdx = true
				for i := 0; i < len(inner); i++ {
					if inner[i] < '0' || inner[i] > '9' {
						isIdx = false
						break
					}
				}
			}
			if !isIdx {
				return false
			}
		}
	}
	if lower == "email" || lower == "emails" || lower == "body.email" || lower == "body.emails" {
		return false
	}
	return mocknoise.IsWHOField(p)
}

func httpLearnNormalizePath(rawPath string) (string, bool) {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.HasSuffix(p, ".") {
		return "", false
	}
	if strings.HasPrefix(p, "body.") {
		rest := strings.TrimPrefix(p, "body.")
		if rest == "" || strings.HasSuffix(rest, ".") {
			return "", false
		}
		return p, true
	}
	return "body." + p, true
}

func httpLearnExtractLeafVals(body []byte, _ []string, add func(path, value string)) bool {
	if len(body) == 0 || add == nil || bytes.IndexByte(body, 0) >= 0 {
		return false
	}
	if pkg.IsJSON(body) {
		doc, ok := decodeJSONDoc(body)
		recordHTTPLearnJSONDecode()
		if !ok {
			return false
		}
		collectHTTPLearnJSONLeaves("", doc, 0, add)
		return true
	}
	if t := bytes.TrimSpace(body); len(t) > 0 && (t[0] == '{' || t[0] == '[') {
		return false
	}
	q, err := url.ParseQuery(string(body))
	if err != nil || len(q) == 0 {
		return false
	}
	emitted := false
	for k, vs := range q {
		if len(vs) == 1 {
			add("body."+k, vs[0])
			emitted = true
		}
	}
	return emitted
}

func httpLearnExtractLeafMap(body []byte) (map[string]string, bool) {
	out := make(map[string]string)
	ok := httpLearnExtractLeafVals(body, nil, func(path, value string) {
		out[path] = value
		if strings.HasPrefix(path, "body.") {
			out[strings.TrimPrefix(path, "body.")] = value
		}
	})
	return out, ok
}

func collectHTTPLearnJSONLeaves(prefix string, v any, depth int, add func(path, value string)) {
	if depth > maxNoiseDetectDepth {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			collectHTTPLearnJSONLeaves(next, child, depth+1, add)
		}
	case []any:
		for i, child := range x {
			collectHTTPLearnJSONLeaves(prefix+"["+strconv.Itoa(i)+"]", child, depth+1, add)
		}
	case string:
		if prefix != "" {
			add("body."+prefix, x)
		}
	case json.Number:
		if prefix != "" {
			add("body."+prefix, x.String())
		}
	case bool:
		if prefix != "" {
			add("body."+prefix, strconv.FormatBool(x))
		}
	}
}

func isHTTPHexEncodedJSON(s string) bool {
	if len(s) < 4 || len(s)%2 != 0 || len(s) > maxNoiseDetectBodyBytes {
		return false
	}
	b0, b1 := s[0], s[1]
	isOpen := (b0 == '7' && (b1 == 'b' || b1 == 'B')) ||
		(b0 == '5' && (b1 == 'b' || b1 == 'B')) ||
		(b0 == '2' && b1 == '0') ||
		(b0 == '0' && (b1 == '9' || b1 == 'a' || b1 == 'A' || b1 == 'd' || b1 == 'D'))
	if !isOpen {
		return false
	}
	decoded, err := hex.DecodeString(s)
	if err != nil {
		return false
	}
	trimmed := bytes.TrimSpace(decoded)
	return len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed)
}

func canonicalHTTPLearnQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		for j, v := range vs {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String()
}

func httpLearnShapeKey(input *req, live destination) string {
	if input == nil || input.url == nil {
		return ""
	}
	base := input.method + " " + live.host + " " + normalizeExactPath(input.url.Path)
	if cq := canonicalHTTPLearnQuery(input.url.Query()); cq != "" {
		return base + "?" + cq
	}
	return base
}

// isHTTPPauseMock reports whether m was recorded outside every test window so
// RecordingPauseIndex places it in a genuine pause rather than inside another
// test's window. RecordingPauseIndex maps timestamps via CurrentIndex(at)+1
// without checking window containment, so per-test or in-window recordings must
// always be classified as otherTest, never otherPause or an active-pause mock.
func isHTTPPauseMock(mockDb integrations.MockMemDb, sched *models.WindowSchedule, m *models.Mock) bool {
	if m == nil {
		return false
	}
	if m.TestModeInfo.Lifetime == models.LifetimePerTest || m.TestModeInfo.IsFiltered {
		return false
	}
	if integrations.MappedToOtherTest(mockDb, m.Name) {
		return false
	}
	if sched != nil {
		if at := models.PlaceOf(m); !at.IsZero() && sched.Contains(at) {
			return false
		}
	}
	return true
}

// guardDynamicClaimNoise routes any ReqBodyNoise candidate collected by
// strictDynamicValServeModeCore through mocknoise.EvaluateLearnGuard so no
// unguarded or unstamped ReqBodyNoise mark is ever persisted onto picked.
func (h *HTTP) guardDynamicClaimNoise(
	ctx context.Context,
	input *req,
	live destination,
	picked *models.Mock,
	pool []*models.Mock,
	mockDb integrations.MockMemDb,
	n strictNoise,
	baseOpts dynamicval.Options,
	proposed map[string][]string,
) (map[string][]string, func(*zap.Logger)) {
	if len(proposed) == 0 {
		return nil, nil
	}
	return h.evaluateDynamicClaimLearnGuard(ctx, input, live, picked, pool, mockDb, n, baseOpts)
}

func (h *HTTP) evaluateDynamicClaimLearnGuard(
	ctx context.Context,
	input *req,
	live destination,
	picked *models.Mock,
	pool []*models.Mock,
	mockDb integrations.MockMemDb,
	n strictNoise,
	baseOpts dynamicval.Options,
) (map[string][]string, func(*zap.Logger)) {
	if picked == nil || picked.Spec.HTTPReq == nil || input == nil || len(input.body) == 0 {
		return nil, nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil, nil
	}
	scope := resolveHTTPLearnScope(ctx, mockDb)
	if scope == mocknoise.ScopeBeforeFirstTest || integrations.LearnEnded(mockDb) {
		return nil, nil
	}
	routeIdx, routeIdxOK, idxErr := h.getOrBuildSameRouteFieldIndex(ctx, input, live, pool, mockDb, n)
	if idxErr != nil || !routeIdxOK || routeIdx == nil {
		return nil, nil
	}
	knownInOther := routeIdx.hasValInOtherMock
	hasConcurrent := picked.TestModeInfo.Concurrent || routeIdx.firstConcurrent != nil
	if !hasConcurrent {
		livePath := ""
		var liveQuery url.Values
		if input.url != nil {
			livePath = normalizeExactPath(input.url.Path)
			liveQuery = input.url.Query()
		}
		for _, m := range pool {
			if m == nil || m.Spec.HTTPReq == nil || !m.TestModeInfo.Concurrent {
				continue
			}
			if string(m.Spec.HTTPReq.Method) != input.method || !sameDestination(live, recordedDestination(m)) {
				continue
			}
			rp, rq := recordedStrictURL(m)
			if normalizeExactPath(rp) == livePath && sameQueryValuesIgnoringKeploy(rq, liveQuery) {
				hasConcurrent = true
				break
			}
		}
	}
	if hasConcurrent {
		return nil, nil
	}
	// Check for any competing unused in-scope same-route sibling so a single-
	// candidate call from strictDynamicValServeModeCore never hides sibling
	// ambiguity in ScopePresentPause or ScopeOpenTest.
	{
		livePath := ""
		var liveQuery url.Values
		if input.url != nil {
			livePath = normalizeExactPath(input.url.Path)
			liveQuery = input.url.Query()
		}
		ownFn := ownedBy(ctx)
		curPause, sched, hasPause := integrations.CurrentPauseIndex(mockDb)
		const maxCompetingScan = 64
		servedTracker := servedInReplayFor(mockDb)
		seenSib := make(map[string]struct{}, 16)
		if picked.Name != "" {
			seenSib[picked.Name] = struct{}{}
		}
		scanned := 0
		checkCompeting := func(list []*models.Mock) bool {
			if len(list) > maxCompetingScan {
				// Fail closed in O(1) rather than scanning unbounded pause buckets per caller.
				return true
			}
			for _, m := range list {
				if scanned >= maxCompetingScan {
					return true
				}
				scanned++
				if m == nil || m == picked || m.Spec.HTTPReq == nil || hasVariables(m) || models.IsMessageDelivery(m) {
					continue
				}
				if m.Name != "" {
					if _, dup := seenSib[m.Name]; dup {
						continue
					}
					seenSib[m.Name] = struct{}{}
				}
				if string(m.Spec.HTTPReq.Method) != input.method || !sameDestination(live, recordedDestination(m)) {
					continue
				}
				rp, rq := recordedStrictURL(m)
				if normalizeExactPath(rp) != livePath || !sameQueryValuesIgnoringKeploy(rq, liveQuery) {
					continue
				}
				if integrations.IsRecordingUsed(mockDb, m) || (servedTracker != nil && m.Name != "" && servedTracker.wasServedInReplay(m.Name)) {
					continue
				}
				switch scope {
				case mocknoise.ScopeOpenTest:
					if ownFn != nil && ownFn(m) && !integrations.InBackground(mockDb, m.Name) {
						return true
					}
				case mocknoise.ScopePresentPause:
					if hasPause && sched != nil && isHTTPPauseMock(mockDb, sched, m) {
						if recPause, placed := integrations.RecordingPauseIndex(sched, m); placed && recPause == curPause {
							return true
						}
					}
				}
			}
			return false
		}
		if routeIdxOK && routeIdx != nil {
			if len(routeIdx.routeMocks) <= 64 {
				if checkCompeting(routeIdx.routeMocks) {
					return nil, nil
				}
			} else if scope == mocknoise.ScopePresentPause && hasPause {
				dk := pauseDestKey{pause: curPause, dest: canonicalHTTPDestKey(live)}
				if routeIdx.byPauseDest != nil {
					if checkCompeting(routeIdx.byPauseDest[dk]) {
						return nil, nil
					}
				} else if routeIdx.byPause != nil {
					if checkCompeting(routeIdx.byPause[curPause]) {
						return nil, nil
					}
				}
			} else if checkCompeting(pool) {
				return nil, nil
			}
		} else if checkCompeting(pool) {
			return nil, nil
		}
	}
	_, _, inboundIdx := httpDynamicValOptions(mockDb)
	if inboundIdx == nil && mockDb != nil {
		inboundIdx, _ = integrations.InboundOriginOf(mockDb)
	}
	setGen, _ := integrations.RecordedSetGenOf(mockDb)
	r5 := httpRule5ForStore(ctx, mockDb, pool, input)
	if r5 != nil {
		r5.SetLiveEntries(extractHTTPClearValuesFromInput(input))
	}
	isExemptDiff := makeHTTPLearnExemptDiffFn(n, baseOpts)
	step2RefusesID := func(cand *models.Mock, normPath, recVal, liveVal string) bool {
		if r5 == nil {
			return true
		}
		r5.SetBareReceiptWrite(isHTTPDataFreeWrite(input, cand))
		return r5.RefusesField(cand, httpRule5FieldKey(normPath), recVal, liveVal)
	}
	shapeKey := httpLearnShapeKey(input, live)
	recBody, recDecOK := decodedRecordedBody(picked.Spec.HTTPReq)
	if !recDecOK {
		return nil, nil
	}
	dec := mocknoise.EvaluateLearnGuard(mocknoise.LearnGuardRequest{
		Engine:              n.noiseEngine,
		Kind:                models.HTTP,
		ShapeKey:            shapeKey,
		SetGen:              setGen,
		Scope:               scope,
		LearnEnded:          integrations.LearnEnded(mockDb),
		TestDirty:           integrations.IsLearnWindowDirty(mockDb),
		LiveBody:            input.body,
		UserNoise:           n.userBodyNoiseRaw,
		Origin:              baseOpts,
		Inbound:             inboundIdx,
		KnownInOther:        knownInOther,
		Step2RefusesIDField: step2RefusesID,
		IsExemptDiff:        isExemptDiff,
		NormalizePath:       httpLearnNormalizePath,
		ExtraForbidden:      isNoiseLearnBlockedKey,
		ExtractLeafVals:     httpLearnExtractLeafVals,
		Candidates: []mocknoise.LearnCandidate{{
			Mock:         picked,
			RecordedBody: recBody,
		}},
	})
	if !dec.Allowed || len(dec.Drift) == 0 {
		return nil, nil
	}
	sortedPaths := dec.SortedPaths
	pickedName := picked.Name
	return dec.Drift, func(logger *zap.Logger) {
		mocknoise.EmitLearnNoticeOnce(logger, setGen, models.HTTP, shapeKey, pickedName, sortedPaths)
	}
}

func makeHTTPLearnExemptDiffFn(n strictNoise, baseOpts dynamicval.Options) func(*models.Mock, string, string, string) bool {
	return func(cand *models.Mock, normPath, recVal, liveVal string) bool {
		if cand == nil || recVal == liveVal {
			return true
		}
		bare := strings.TrimPrefix(normPath, "body.")
		if !n.body.Empty() && (n.body.Covers(bare, recVal, true) || n.body.Covers(normPath, recVal, true)) {
			return true
		}
		if len(n.userBodyNoiseRaw) > 0 {
			if _, ok := n.userBodyNoiseRaw[normPath]; ok {
				return true
			}
			if _, ok := n.userBodyNoiseRaw[bare]; ok {
				return true
			}
		}
		// Never treat bare un-obfuscated [REDACTED]/ENC: literals as exempt so
		// EvaluateLearnGuard refuses them rather than silently serving.
		if isHTTPMaskedOrRedactedLiteral(recVal) && !isHTTPMockObfuscatedOrPIIMasked(cand, normPath, recVal) {
			return false
		}
		if isHTTPMockObfuscatedOrPIIMasked(cand, normPath, recVal) {
			return true
		}
		if isDateOrTimestampLikePair(recVal, liveVal) {
			return true
		}
		pairOpts := baseOpts
		pairOpts.RecordedAt = recordedTimestampOf(cand)
		v, kind, _ := dynamicval.MatchFieldValueVerdict(normPath, recVal, liveVal, pairOpts)
		return v == dynamicval.VerdictAppMinted || (v == dynamicval.VerdictUnclear && kind == dynamicval.KindMeasured)
	}
}

// httpBodyDiffsAllMaskedOnly reports whether cand differs from input ONLY on
// body leaf values explicitly covered by PII masking metadata (keployPIIFields)
// or Mock.Noise obfuscation patterns, with zero unmasked non-exempt diffs.
func httpBodyDiffsAllMaskedOnly(
	ctx context.Context,
	input *req,
	cand *models.Mock,
	n strictNoise,
	liveLeaves map[string]string,
	liveLeavesOK bool,
) bool {
	if cand == nil || cand.Spec.HTTPReq == nil || input == nil || !liveLeavesOK {
		return false
	}
	if !mockMadeWithPIIMasking(cand) && len(cand.Noise) == 0 {
		return false
	}
	k := newStrictKnown(cand, n, nil)
	k.envCtx = ctx
	bodyDiffs := k.bodyDiffs(cand.Spec.HTTPReq, input)
	if len(bodyDiffs) == 0 {
		return false
	}
	recBody, recDecOK := decodedRecordedBody(cand.Spec.HTTPReq)
	if !recDecOK {
		return false
	}
	recLeaves, okR := httpLearnExtractLeafMap(recBody)
	if !okR {
		return false
	}
	sawMasked := false
	for _, f := range bodyDiffs {
		if f.clock {
			continue
		}
		if f.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		rv, hasR := recLeaves[f.diff.Path]
		lv, hasL := liveLeaves[f.diff.Path]
		if !hasR || !hasL || rv == lv {
			return false
		}
		if !isHTTPMockObfuscatedOrPIIMasked(cand, f.diff.Path, rv) {
			return false
		}
		sawMasked = true
	}
	return sawMasked
}

func httpIsNewIDOnlyMatch(
	ctx context.Context,
	input *req,
	cand *models.Mock,
	n strictNoise,
	baseOpts dynamicval.Options,
	getR5 func() *integrations.LearnedMarkRule5Lookup,
	liveLeaves map[string]string,
	liveLeavesOK bool,
) bool {
	if cand == nil || cand.Spec.HTTPReq == nil || input == nil || !liveLeavesOK {
		return false
	}
	k := newStrictKnown(cand, n, nil)
	k.envCtx = ctx
	bodyDiffs := k.bodyDiffs(cand.Spec.HTTPReq, input)
	if len(bodyDiffs) == 0 {
		return false
	}
	recLeaves, okR := httpLearnExtractLeafMap(recordedBody(cand.Spec.HTTPReq))
	if !okR {
		return false
	}
	pairOpts := baseOpts
	pairOpts.RecordedAt = recordedTimestampOf(cand)
	sawNewID := false
	for _, f := range bodyDiffs {
		if f.clock {
			continue
		}
		if f.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		if isNoiseLearnBlockedKey(f.diff.Path) {
			return false
		}
		rv, hasR := recLeaves[f.diff.Path]
		lv, hasL := liveLeaves[f.diff.Path]
		if !hasR || !hasL || rv == lv {
			return false
		}
		if isHTTPMockObfuscatedOrPIIMasked(cand, f.diff.Path, rv) {
			continue
		}
		if isHTTPMaskedOrRedactedLiteral(rv) || isHTTPHexEncodedJSON(rv) || isHTTPHexEncodedJSON(lv) {
			return false
		}
		if getR5 != nil {
			if r5 := getR5(); r5 != nil {
				r5.SetBareReceiptWrite(isHTTPDataFreeWrite(input, cand))
				if r5.RefusesField(cand, httpRule5FieldKey(f.diff.Path), rv, lv) {
					return false
				}
			}
		}
		v, kind, _ := dynamicval.MatchFieldValueVerdict(f.diff.Path, rv, lv, pairOpts)
		if v == dynamicval.VerdictAppMinted || (v == dynamicval.VerdictUnclear && kind == dynamicval.KindMeasured) {
			sawNewID = true
			continue
		}
		return false
	}
	return sawNewID
}

// selectNarrowRouteCandidates returns an O(1) candidate subset for large
// (>64) same-route pools using exact-body hashes and rarest non-overflow
// leaf posting lists, falling back to a small bounded sample of in-scope
// mocks so ambiguous 30k pools still report >=2 unused candidates in O(1).
func (idx *sameRouteFieldIndex) selectNarrowRouteCandidates(
	liveBody []byte,
	liveLeaves map[string]string,
	liveLeavesOK bool,
	scope mocknoise.LearnScope,
	curPause int,
	hasPause bool,
	isUsed func(*models.Mock) bool,
) []*models.Mock {
	return idx.selectNarrowRouteCandidatesFiltered(liveBody, liveLeaves, liveLeavesOK, scope, curPause, hasPause, isUsed, nil)
}

func (idx *sameRouteFieldIndex) selectNarrowRouteCandidatesFiltered(
	liveBody []byte,
	liveLeaves map[string]string,
	liveLeavesOK bool,
	scope mocknoise.LearnScope,
	curPause int,
	hasPause bool,
	isUsed func(*models.Mock) bool,
	isEligible func(*models.Mock) bool,
) []*models.Mock {
	if idx == nil {
		return nil
	}
	out := make([]*models.Mock, 0, 16)
	seen := make(map[*models.Mock]struct{}, 16)
	add := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if _, dup := seen[m]; dup {
			return false
		}
		if isEligible != nil && !isEligible(m) {
			return false
		}
		seen[m] = struct{}{}
		out = append(out, m)
		return true
	}
	if idx.firstConcurrent != nil {
		if _, dup := seen[idx.firstConcurrent]; !dup {
			seen[idx.firstConcurrent] = struct{}{}
			out = append(out, idx.firstConcurrent)
		}
	}
	rawBH := hashBodyTrimmed(liveBody)
	exactAdded := 0
	exactHits := idx.byExactBody[rawBH]
	for _, m := range exactHits {
		if exactAdded >= maxRouteExactBodyPostingLen {
			break
		}
		if add(m) {
			exactAdded++
		}
	}
	if len(exactHits) == 0 && len(liveBody) > 0 && len(liveBody) <= maxNoiseDetectBodyBytes && pkg.IsJSON(liveBody) {
		if doc, ok := decodeJSONDoc(liveBody); ok {
			if canon, mErr := json.Marshal(doc); mErr == nil {
				if cbh := hashBodyTrimmed(canon); cbh != rawBH {
					for _, m := range idx.byExactBody[cbh] {
						if exactAdded >= maxRouteExactBodyPostingLen {
							break
						}
						if add(m) {
							exactAdded++
						}
					}
				}
			}
		}
	}
	if liveLeavesOK && len(liveLeaves) > 0 && len(idx.byFieldVal) > 0 {
		// Pick up to two rarest non-overflow posting lists so any 1-field-drift
		// candidate sharing >= 1 non-common leaf is found in O(1).
		var bestList, secondList []*models.Mock
		for path, val := range liveLeaves {
			normPath := collapseClockArrayIndices(strings.TrimPrefix(path, "body."))
			valKey, ok := normRouteScalarKey(val)
			if !ok {
				continue
			}
			vh := hashRouteKey(valKey)
			if idx.byFieldValOverflow != nil && idx.byFieldValOverflow[normPath][vh] {
				continue
			}
			list := idx.byFieldVal[normPath][vh]
			if len(list) == 0 {
				continue
			}
			if bestList == nil || len(list) < len(bestList) {
				secondList = bestList
				bestList = list
			} else if secondList == nil || len(list) < len(secondList) {
				secondList = list
			}
		}
		for _, m := range bestList {
			add(m)
		}
		for _, m := range secondList {
			add(m)
		}
	}
	// In present-pause scope, always inspect up to 2 eligible unused (then
	// used) candidates from the active pause bucket in O(1) so earlier pauses
	// or query/mapped mismatches never crowd out the present pause's own
	// recording.
	if scope == mocknoise.ScopePresentPause && hasPause && idx.byPause != nil {
		if pauseList := idx.byPause[curPause]; len(pauseList) > 0 {
			addedUnused := 0
			for _, m := range pauseList {
				if isUsed != nil && isUsed(m) {
					continue
				}
				if add(m) {
					addedUnused++
					if addedUnused >= 2 {
						break
					}
				}
			}
			if addedUnused == 0 {
				addedUsed := 0
				for _, m := range pauseList {
					if add(m) {
						addedUsed++
						if addedUsed >= 2 {
							break
						}
					}
				}
			}
		}
	}
	// If no exact/leaf/in-pause candidate matched (e.g. stranger value on a
	// uniform 30k pool), include up to 2 representative unused mocks first so
	// ambiguity (>=2 unused) or sole-candidate evaluation completes in O(1).
	if len(out) < 2 {
		for _, m := range idx.routeMocks {
			if isUsed != nil && isUsed(m) {
				continue
			}
			if add(m) && len(out) >= 2 {
				break
			}
		}
	}
	if len(out) < 2 {
		for _, m := range idx.routeMocks {
			if add(m) && len(out) >= 2 {
				break
			}
		}
	}
	return out
}

// httpLearnServeAdapter binds HTTP/1.1's exact protocol hooks to the single
// shared mocknoise.LearnServe entry point (all 10 methods required by interface).
type httpLearnServeAdapter struct {
	h                   *HTTP
	ctx                 context.Context
	input               *req
	live                destination
	pool                []*models.Mock
	mockDb              integrations.MockMemDb
	rootDb              integrations.MockMemDb
	scope               mocknoise.LearnScope
	n                   strictNoise
	liveIsJSON          bool
	collectKnownInOther func(chosenMock, val string) (known bool, complete bool)
	r5Once              bool
	r5                  *integrations.LearnedMarkRule5Lookup
	isExemptDiff        func(*models.Mock, string, string, string) bool
	otherCallMemo       map[*models.Mock]bool
	consumedServed      *models.Mock
	consumeErr          error
}

func (a *httpLearnServeAdapter) LeafExtractor() mocknoise.LearnLeafExtractor {
	if a.liveIsJSON {
		return mocknoise.JSONBodyLeafExtractor()
	}
	return mocknoise.CustomLeafExtractor(httpLearnExtractLeafVals)
}

func (a *httpLearnServeAdapter) IsOtherCall(cand *models.Mock) bool {
	if cand == nil || cand.Spec.HTTPReq == nil {
		return true
	}
	if a.scope == mocknoise.ScopePresentPause && integrations.MappedToOtherTest(a.mockDb, cand.Name) {
		return true
	}
	if a.otherCallMemo != nil {
		if v, ok := a.otherCallMemo[cand]; ok {
			return v
		}
	}
	other := hasBlockedAuthOrIdentityHeaderDiff(a.input, cand, a.n) ||
		len(strictHeadDiff(a.ctx, a.input, a.live, cand, a.n)) > 0
	if !other {
		k := newStrictKnown(cand, a.n, nil)
		k.envCtx = a.ctx
		if len(k.clockDiffs(a.ctx, a.input, cand)) > 0 {
			other = true
		}
	}
	if a.otherCallMemo != nil {
		a.otherCallMemo[cand] = other
	}
	return other
}

func (a *httpLearnServeAdapter) FinalGate(cand *models.Mock, _ bool, _ bool) bool {
	return httpFinalMayServe(a.ctx, a.mockDb, a.input, cand, a.pool)
}

func (a *httpLearnServeAdapter) KnownInOther(chosenMock, val string) (bool, bool) {
	if a.collectKnownInOther == nil {
		return true, false
	}
	return a.collectKnownInOther(chosenMock, val)
}

func (a *httpLearnServeAdapter) getR5() *integrations.LearnedMarkRule5Lookup {
	if !a.r5Once {
		a.r5Once = true
		a.r5 = httpRule5ForStore(a.ctx, a.mockDb, a.pool, a.input)
		if a.r5 != nil {
			a.r5.SetLiveEntries(extractHTTPClearValuesFromInput(a.input))
		}
	}
	return a.r5
}

func (a *httpLearnServeAdapter) Step2RefusesIDField(cand *models.Mock, normPath, recVal, liveVal string) bool {
	r5 := a.getR5()
	if r5 == nil {
		return true
	}
	r5.SetBareReceiptWrite(isHTTPDataFreeWrite(a.input, cand))
	return r5.RefusesField(cand, httpRule5FieldKey(normPath), recVal, liveVal)
}

func (a *httpLearnServeAdapter) IsExemptDiff(cand *models.Mock, normPath, recVal, liveVal string) bool {
	return a.isExemptDiff(cand, normPath, recVal, liveVal)
}

func (a *httpLearnServeAdapter) NormalizePath(path string) (string, bool) {
	return httpLearnNormalizePath(path)
}

func (a *httpLearnServeAdapter) ExtraForbidden(path string) bool {
	return isNoiseLearnBlockedKey(path)
}

func (a *httpLearnServeAdapter) MatchOtherPause(_ *models.Mock, exactMatch, newIDOnlyMatch bool) bool {
	return exactMatch || newIDOnlyMatch
}

func (a *httpLearnServeAdapter) Consume(original, finished *models.Mock, learned bool) bool {
	if original == nil {
		return false
	}
	if err := a.ctx.Err(); err != nil {
		a.consumeErr = err
		return false
	}
	if allow := beforeClaimHook(a.ctx); allow != nil && !allow(original) {
		a.consumeErr = errClaimPreempted
		return false
	}
	if a.rootDb != nil && integrations.WindowKindActive(a.rootDb, models.HTTP) {
		_ = integrations.AdmitWindowMock(a.rootDb, original)
	}
	if learned {
		gateCand := finished
		if gateCand == nil {
			gateCand = original
		}
		if !httpFinalMayServe(a.ctx, a.mockDb, a.input, gateCand, a.pool) {
			a.consumeErr = errMayServeRefused
			return false
		}
		served, err := withResponse(original)
		if err != nil {
			a.consumeErr = err
			return false
		}
		var drift map[string][]string
		if finished != nil && len(finished.Spec.ReqBodyNoise) > 0 {
			drift = finished.Spec.ReqBodyNoise
		}
		if !a.h.consumeWith(a.ctx, original, a.mockDb, func(spec *models.MockSpec) {
			if len(drift) > 0 {
				mocknoise.AttachAutoLearnedNoise(spec, drift)
			}
			if finished != nil && len(finished.Spec.Metadata) > 0 {
				if v, ok := finished.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey]; ok && v != "" {
					if spec.Metadata == nil {
						spec.Metadata = make(map[string]string, 1)
					}
					spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey] = v
				}
			}
		}) {
			return false
		}
		bumpHTTPRefusalCacheVersion(a.mockDb)
		if served == original {
			cp := *original
			served = &cp
		}
		if len(drift) > 0 {
			mocknoise.AttachAutoLearnedNoise(&served.Spec, drift)
		}
		if finished != nil && len(finished.Spec.Metadata) > 0 {
			if v, ok := finished.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey]; ok && v != "" {
				if served.Spec.Metadata == nil {
					served.Spec.Metadata = make(map[string]string, 1)
				}
				served.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey] = v
			}
		}
		a.consumedServed = served
		return true
	}
	served, claimed, err := a.h.claim(a.ctx, original, a.mockDb, nil, nil)
	if err != nil {
		a.consumeErr = err
		return false
	}
	if !claimed || served == nil {
		return false
	}
	a.consumedServed = served
	return true
}

var _ mocknoise.LearnServeAdapter = (*httpLearnServeAdapter)(nil)

func httpUnwrapRunPlacer(db integrations.MockMemDb) integrations.RunPlacer {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		if rp, ok := cur.(integrations.RunPlacer); ok {
			return rp
		}
		if u, ok := cur.(interface{ RootMockMemDb() integrations.MockMemDb }); ok {
			if next := u.RootMockMemDb(); next != nil && next != cur {
				cur = next
				continue
			}
		}
		if bp, ok := cur.(interface{ BaseMockDb() integrations.MockMemDb }); ok {
			if next := bp.BaseMockDb(); next != nil && next != cur {
				cur = next
				continue
			}
		}
		break
	}
	return nil
}

func httpLearnWindowArgs(
	db integrations.MockMemDb,
	scope mocknoise.LearnScope,
) (sched *models.WindowSchedule, curStart, curEnd, firstTestStart time.Time, curTC string) {
	sched = integrations.RecordedWindowScheduleOf(db)
	rp := httpUnwrapRunPlacer(db)
	var rpPlace models.RunPlace
	if rp != nil {
		rpPlace = rp.RunPlace()
		if sched == nil {
			sched = rpPlace.Windows
		}
	}
	curPause, pauseSched, hasCurPause := integrations.CurrentPauseIndex(db)
	if sched == nil {
		sched = pauseSched
	}
	if sched != nil && sched.Len() > 0 {
		firstTestStart = sched.Window(0).Start
	}

	switch scope {
	case mocknoise.ScopeOpenTest:
		if sv, hasSV := integrations.SequenceViewOf(db); hasSV && sv.Test != "" {
			curTC = sv.Test
		}
		if db != nil {
			curStart, curEnd = db.CurrentTestWindow()
		}
		if curStart.IsZero() && curTC != "" && sched != nil {
			if tw, okTW := sched.Of(curTC); okTW {
				curStart, curEnd = tw.Start, tw.End
			}
		}
		if curStart.IsZero() && rpPlace.Windows != nil && rpPlace.Reached > 0 && rpPlace.Reached%2 == 1 {
			winIdx := (rpPlace.Reached - 1) / 2
			if winIdx >= 0 && winIdx < rpPlace.Windows.Len() {
				tw := rpPlace.Windows.Window(winIdx)
				curStart, curEnd = tw.Start, tw.End
				if curTC == "" {
					curTC = tw.TestCase
				}
			}
		}
	case mocknoise.ScopePresentPause:
		if hasCurPause && sched != nil && sched.Len() > 0 && curPause > 0 {
			if curPause < sched.Len() {
				curStart = sched.Window(curPause - 1).End
				curEnd = sched.Window(curPause).Start
			} else {
				curStart = sched.Window(sched.Len() - 1).End.Add(time.Nanosecond)
			}
		}
	}
	return sched, curStart, curEnd, firstTestStart, curTC
}

func httpLearnCollectShapeOf(m *models.Mock) (string, bool) {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return "", false
	}
	if hasVariables(m) || models.IsMessageDelivery(m) {
		return "", false
	}
	recDest := recordedDestination(m)
	recPath, recQuery := recordedStrictURL(m)
	base := string(m.Spec.HTTPReq.Method) + " " + recDest.host + " " + normalizeExactPath(recPath)
	if cq := canonicalHTTPLearnQuery(recQuery); cq != "" {
		return base + "?" + cq, true
	}
	return base, true
}

func httpLearnCollectFields(m *models.Mock, emitField func(path, val string)) (body []byte, jsonBody *mocknoise.JSONBody, truncated bool, ok bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, nil, false, false
	}
	rawBody, decOK := decodedRecordedBodyBounded(m.Spec.HTTPReq, maxNoiseDetectBodyBytes)
	if !decOK {
		return nil, nil, true, false
	}
	if len(rawBody) == 0 {
		return nil, nil, false, true
	}
	if len(rawBody) > maxNoiseDetectBodyBytes {
		return nil, nil, true, false
	}
	if bytes.IndexByte(rawBody, 0) >= 0 {
		return nil, nil, true, false
	}
	if pkg.IsJSON(rawBody) {
		if httpLearnExtractLeafVals(rawBody, nil, emitField) {
			return rawBody, mocknoise.NewJSONBody(rawBody), false, true
		}
		return nil, nil, true, false
	}
	if httpLearnExtractLeafVals(rawBody, nil, emitField) {
		return rawBody, nil, false, true
	}
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		return nil, nil, true, false
	}
	if emitField != nil {
		emitField("body", string(rawBody))
	}
	return rawBody, nil, false, true
}

func resolveHTTPMockByName(mockDb, rootDb integrations.MockMemDb, pool []*models.Mock, name string) (*models.Mock, bool) {
	if name == "" {
		return nil, false
	}
	hydrate := func(m *models.Mock) (*models.Mock, bool) {
		if m == nil || m.Name != name {
			return nil, false
		}
		if m.HasSpilledResponse() || m.Spec.HTTPResp == nil {
			h, err := withResponse(m)
			if err != nil || h == nil {
				return nil, false
			}
			return h, true
		}
		return m, true
	}
	for _, m := range pool {
		if m != nil && m.Name == name {
			return hydrate(m)
		}
	}
	if mockDb != nil {
		if mk, supported, err := integrations.LoadWindowMockByName(mockDb, models.HTTP, name); err == nil && supported && mk != nil {
			return hydrate(mk)
		}
	}
	if rootDb != nil && rootDb != mockDb {
		if mk, supported, err := integrations.LoadWindowMockByName(rootDb, models.HTTP, name); err == nil && supported && mk != nil {
			return hydrate(mk)
		}
	}
	if mockDb != nil {
		if unfilt, err := mockDb.GetUnFilteredMocks(); err == nil {
			for _, m := range unfilt {
				if m != nil && m.Name == name {
					return hydrate(m)
				}
			}
		}
		if filt, err := mockDb.GetFilteredMocks(); err == nil {
			for _, m := range filt {
				if m != nil && m.Name == name {
					return hydrate(m)
				}
			}
		}
	}
	target := rootDb
	if target == nil {
		target = mockDb
	}
	if target != nil {
		var found *models.Mock
		_, _ = integrations.RangeAllRecordedSet(target, func(candName string, load func() (*models.Mock, error)) bool {
			if candName != name {
				return true
			}
			if mk, err := load(); err == nil && mk != nil {
				found = mk
			}
			return false
		})
		if found != nil {
			return hydrate(found)
		}
	}
	return nil, false
}

// strictPickPass1Learn invokes the single shared LearnSetCache + CollectForLearnWithKnown +
// LearnServe pipeline for HTTP/1.1 pass-1 selection and guarded automatic noise
// learning (open tests and pauses), delegating all collection, ordering, guard,
// FinalGate, and Consume rules to mocknoise.
func (h *HTTP) strictPickPass1Learn(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	allowDynamic bool,
) (*models.Mock, *answeredSequence, bool, error) {
	if input == nil || input.url == nil || len(input.body) > maxNoiseDetectBodyBytes {
		return nil, nil, false, nil
	}
	if len(input.body) == 0 && !isReadOnlyHTTPInput(input) {
		return nil, nil, false, nil
	}
	scope := resolveHTTPLearnScope(ctx, mockDb)
	if scope == mocknoise.ScopeBeforeFirstTest {
		return nil, nil, false, nil
	}
	detectOn := n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() && !n.noiseEngine.StrictEnabled()
	if scope != mocknoise.ScopeOpenTest && scope != mocknoise.ScopePresentPause {
		return nil, nil, false, nil
	}

	rootDb, _ := cacheKeyBase(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}

	baseOpts, _, inboundIdx := httpDynamicValOptions(mockDb)
	originUnread := false
	if mockDb != nil {
		if inb, unread := integrations.InboundOriginOf(mockDb); unread {
			originUnread = true
			baseOpts.IndexIncomplete = true
		} else if inboundIdx == nil && inb != nil {
			inboundIdx = inb
		}
	}
	cs, hasCursor := mockDb.(integrations.MockCursor)
	servedTracker := servedInReplayFor(mockDb)
	unmaskedN := unmaskedStrictNoise(n)

	// Parse live body leaves ONCE outside any candidate loop (never per candidate).
	liveLeaves, liveLeavesOK := httpLearnExtractLeafMap(input.body)
	shapeKey := httpLearnShapeKey(input, live)
	if shapeKey == "" {
		return nil, nil, false, nil
	}

	setGen, hasSetGen := integrations.RecordedSetGenOf(mockDb)
	if !hasSetGen || setGen == 0 {
		setGen, _ = integrations.RecordedSetGenOf(rootDb)
	}
	collectSetGen := setGen
	if !integrations.KeptGeneration(collectSetGen) {
		collectSetGen = 0
	}
	learnEnded := integrations.LearnEnded(mockDb) || integrations.LearnEnded(rootDb)
	testDirty := integrations.IsLearnWindowDirty(mockDb) || integrations.IsLearnWindowDirty(rootDb)
	isReadCall := isReadOnlyOrLookupHTTPInput(input)
	sched, curStart, curEnd, firstTestStart, curTC := httpLearnWindowArgs(mockDb, scope)

	var setCache *mocknoise.LearnSetCache
	if hasSetGen && setGen > 0 && integrations.KeptGeneration(setGen) {
		if _, hasRestage := rootDb.(integrations.Restaged); hasRestage {
			setCache = integrations.LearnSetCacheFor(mockDb)
		}
	}
	var collectLoader mocknoise.LearnSetLoader
	var collectSource mocknoise.LearnCollectSource
	if _, hasAllReq := mockDb.(integrations.AllRecordedSetRequestsOnlyRanger); hasAllReq {
		collectLoader = integrations.RangeAllRecordedSetLoader(mockDb, models.HTTP, nil)
	} else if _, hasAll := mockDb.(integrations.AllRecordedSetRanger); hasAll {
		collectLoader = integrations.RangeAllRecordedSetLoader(mockDb, models.HTTP, nil)
	} else if _, hasAllReq := rootDb.(integrations.AllRecordedSetRequestsOnlyRanger); hasAllReq {
		collectLoader = integrations.RangeAllRecordedSetLoader(mockDb, models.HTTP, nil)
	} else if _, hasAll := rootDb.(integrations.AllRecordedSetRanger); hasAll {
		collectLoader = integrations.RangeAllRecordedSetLoader(mockDb, models.HTTP, nil)
	} else {
		collectSource = func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
			recordHTTPLearnRouteBuild()
			visited := false
			whole, err := integrations.RangeRecordedSet(mockDb, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
				visited = true
				recordHTTPLearnRouteLoad()
				return visit(name, load)
			})
			if whole || err != nil || visited {
				return whole, err
			}
			return integrations.RangeAllRecordedSet(mockDb, func(name string, load func() (*models.Mock, error)) bool {
				recordHTTPLearnRouteLoad()
				return visit(name, load)
			})
		}
	}
	if collectLoader != nil {
		baseLoader := collectLoader
		collectLoader = func(loadCtx context.Context) ([]*models.Mock, bool, error) {
			recordHTTPLearnRouteBuild()
			ms, ok, err := baseLoader(loadCtx)
			if httpLearnRouteLoadsForTest.Load() != nil {
				for range ms {
					recordHTTPLearnRouteLoad()
				}
			}
			return ms, ok, err
		}
	}

	liveIsJSON := len(input.body) > 0 && pkg.IsJSON(input.body)
	var liveJSON *mocknoise.JSONBody
	if liveIsJSON {
		liveJSON = mocknoise.NewJSONBody(input.body)
	}

	adapter := &httpLearnServeAdapter{
		h:             h,
		ctx:           ctx,
		input:         input,
		live:          live,
		pool:          pool,
		mockDb:        mockDb,
		rootDb:        rootDb,
		scope:         scope,
		n:             n,
		liveIsJSON:    liveIsJSON,
		isExemptDiff:  makeHTTPLearnExemptDiffFn(n, baseOpts),
		otherCallMemo: make(map[*models.Mock]bool, 8),
	}

	isUsed := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if integrations.IsRecordingUsed(mockDb, m) || (servedTracker != nil && servedTracker.wasServedInReplay(m.Name)) {
			return true
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
			isOwn := own != nil && own(m)
			if cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
				return true
			}
		}
		return false
	}

	resolve := func(name string) (*models.Mock, bool) {
		if liveM, ok := resolveHTTPMockByName(mockDb, rootDb, nil, name); ok {
			return liveM, true
		}
		return resolveHTTPMockByName(mockDb, rootDb, pool, name)
	}

	matchLive := func(m *models.Mock, _ []byte, _ *mocknoise.JSONBody) (exactMatch bool, newIDOnlyMatch bool, otherFieldVals map[string]string) {
		if m == nil || m.Spec.HTTPReq == nil {
			return false, false, nil
		}
		identityChanged := adapter.IsOtherCall(m)
		if identityChanged {
			return false, false, nil
		}
		liveCand := m
		if isReadCall && isUsed(m) && len(m.Spec.ReqBodyNoise) == 0 {
			if liveM, ok := resolve(m.Name); ok && liveM != nil && len(liveM.Spec.ReqBodyNoise) > 0 {
				liveCand = liveM
			}
		}
		exact := strictFitsMock(ctx, input, live, liveCand, unmaskedN) ||
			httpBodyDiffsAllMaskedOnly(ctx, input, liveCand, unmaskedN, liveLeaves, liveLeavesOK)
		if exact {
			return true, false, nil
		}
		// A reusable recording that just gained an auto-learned ReqBodyNoise
		// mark from a winning concurrent peer in the same wave matches via
		// that learned mark under normal strictNoise (so waiting peers serve
		// the reusable answer instead of refusing).
		if liveCand != m && strictFitsMock(ctx, input, live, liveCand, n) {
			return true, false, nil
		}
		newID := allowDynamic && !n.noiseStrict && (detectOn || scope == mocknoise.ScopePresentPause) &&
			httpIsNewIDOnlyMatch(ctx, input, liveCand, n, baseOpts, adapter.getR5, liveLeaves, liveLeavesOK)
		return false, newID, nil
	}

	recordings, collectKnownInOther, collectComplete := mocknoise.CollectForLearnWithKnown(mocknoise.LearnCollectRequest{
		Ctx:             ctx,
		Engine:          n.noiseEngine,
		SetCache:        setCache,
		SetGen:          collectSetGen,
		Kind:            models.HTTP,
		CacheNamespace:  "http",
		Scope:           scope,
		ShapeKey:        shapeKey,
		WindowSchedule:  sched,
		CurrentStart:    curStart,
		CurrentEnd:      curEnd,
		FirstTestStart:  firstTestStart,
		CurrentTestCase: curTC,
		OriginMissing:   originUnread,
		IsReadCall:      isReadCall,
		IsUsed:          isUsed,
		Source:          collectSource,
		Loader:          collectLoader,
		ShapeOf:         httpLearnCollectShapeOf,
		Fields:          httpLearnCollectFields,
		MatchLive:       matchLive,
		Resolve:         resolve,
	})
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, false, ctx.Err()
	}
	if !collectComplete || len(recordings) == 0 {
		return nil, nil, false, nil
	}
	if !originUnread && inboundIdx != nil && baseOpts.IndexIncomplete {
		baseOpts.IndexIncomplete = false
	}
	adapter.collectKnownInOther = collectKnownInOther

	res := mocknoise.LearnServe(
		n.noiseEngine,
		models.HTTP,
		scope,
		shapeKey,
		setGen,
		learnEnded,
		testDirty,
		input.body,
		liveJSON,
		n.userBodyNoiseRaw,
		baseOpts,
		inboundIdx,
		recordings,
		collectComplete,
		adapter,
	)
	if adapter.consumeErr != nil {
		return nil, nil, false, adapter.consumeErr
	}

	switch res.Outcome {
	case mocknoise.LearnServeServe:
		chosen := res.Chosen
		if chosen == nil {
			chosen = res.Served
		}
		if chosen == nil {
			return nil, nil, false, nil
		}
		if res.Consumed {
			served := adapter.consumedServed
			if served == nil {
				var err error
				served, err = withResponse(res.Served)
				if err != nil {
					return nil, nil, false, err
				}
			}
			if res.Learned {
				res.EmitNotice(h.Logger)
			}
			if servedTracker != nil {
				servedTracker.recordServedWithDateSig(chosen.Name, "")
			}
			return served, nil, false, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		if allow := beforeClaimHook(ctx); allow != nil && !allow(chosen) {
			return nil, nil, false, errClaimPreempted
		}
		servedSrc := res.Served
		if servedSrc == nil {
			servedSrc = chosen
		}
		served, err := withResponse(servedSrc)
		if err != nil {
			return nil, nil, false, err
		}
		if servedTracker != nil {
			servedTracker.recordServedWithDateSig(chosen.Name, "")
		}
		return served, nil, false, nil

	case mocknoise.LearnServeRefuse:
		return nil, nil, false, errLearnServeRefused

	default:
		return nil, nil, false, nil
	}
}

// claimAutoLearned claims a mock chosen by guarded pass-1 automatic noise
// learning: evaluates the final MayServe gate against checkClone (which carries
// the per-field AutoLearnedNoiseMetaKey stamp without mutating the pooled
// mock), loads the response, and persists both ReqBodyNoise and the per-field
// stamp onto the store copy via mocknoise.AttachAutoLearnedNoise.
func (h *HTTP) claimAutoLearned(
	ctx context.Context,
	input *req,
	m *models.Mock,
	checkClone *models.Mock,
	pool []*models.Mock,
	mockDb integrations.MockMemDb,
	detectedNoise map[string][]string,
) (served *models.Mock, claimed bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if allow := beforeClaimHook(ctx); allow != nil && !allow(m) {
		return nil, false, errClaimPreempted
	}
	gateCand := checkClone
	if gateCand == nil {
		gateCand = m
	}
	if !httpFinalMayServe(ctx, mockDb, input, gateCand, pool) {
		return nil, false, errMayServeRefused
	}
	served, err = withResponse(m)
	if err != nil {
		return nil, false, err
	}
	if !h.consumeWith(ctx, m, mockDb, func(spec *models.MockSpec) {
		mocknoise.AttachAutoLearnedNoise(spec, detectedNoise)
	}) {
		return nil, false, nil
	}
	bumpHTTPRefusalCacheVersion(mockDb)
	if served == m {
		cp := *m
		served = &cp
	}
	mocknoise.AttachAutoLearnedNoise(&served.Spec, detectedNoise)
	return served, true, nil
}
