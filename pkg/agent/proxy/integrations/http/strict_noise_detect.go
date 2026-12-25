package http

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	// maxNoiseDetectBodyBytes bounds per-candidate JSON/form body inspection
	// when --mock-noise-detection is active so oversized payloads stay fast
	// and memory-bounded without wall-clock limits.
	maxNoiseDetectBodyBytes = 1 << 20 // 1 MiB
	maxNoiseDetectDepth     = 64
)

type strictNoiseDetectCandidate struct {
	mock     *models.Mock
	detected map[string][]string
}

// strictNoiseDetectFits runs ONLY when --mock-noise-detection (or legacy
// --schema-noise-detection) is enabled and --mock-noise-strict is OFF.
//
// It serves and persists ReqBodyNoise ONLY when:
//   - method, path, query, destination/container key, request-meaning headers,
//     and clocks match strictly;
//   - noiseEngine.Detect accepts the body diff (JSON or form-urlencoded value
//     changes only; never type changes, missing/added keys, or opaque bodies);
//   - no newly detected path is guarded by a user keploy.yml regex pattern or
//     barred by a declared clock rule;
//   - every newly differing field outside already-known noise is classified as
//     dynamicval.VerdictAppMinted by the shared dynamicval package (never an
//     ordinary business value or an unclear value).
func strictNoiseDetectFits(ctx context.Context, input *req, live destination, pool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise) ([]strictNoiseDetectCandidate, error) {
	if input == nil || len(input.body) == 0 || len(input.body) > maxNoiseDetectBodyBytes {
		return nil, nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil, nil
	}

	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	sieve := newStrictSieve(input, n)
	hasEnv := envrewrite.Active(ctx)
	seen := make(map[*models.Mock]struct{}, len(pool))
	var fits []strictNoiseDetectCandidate

	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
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
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		detected, ok := strictNoiseDetectMatchesMock(ctx, input, live, m, n, opts)
		if !ok {
			continue
		}
		fits = append(fits, strictNoiseDetectCandidate{mock: m, detected: detected})
	}
	return fits, nil
}

func strictNoiseDetectMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, opts dynamicval.Options) (map[string][]string, bool) {
	r := m.Spec.HTTPReq
	if r == nil {
		return nil, false
	}
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return nil, false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return nil, false
	}
	recBody := recordedBody(r)
	if len(recBody) == 0 || len(recBody) > maxNoiseDetectBodyBytes {
		return nil, false
	}
	detected, comparable := n.noiseEngine.Detect(m, input.body, n.userBodyNoiseRaw)
	if !comparable || len(detected) == 0 {
		return nil, false
	}

	// Build a normalized clock set (collapsing array indices like [0] -> [])
	// so array-element clocks in m.Spec.Clocks are never duplicated into
	// ReqBodyNoise.
	clockLegacy := make(map[string]struct{}, len(k.clocks))
	for cp := range k.clocks {
		clockLegacy[cp] = struct{}{}
		clockLegacy[collapseClockArrayIndices(cp)] = struct{}{}
	}
	// Never learn over a path guarded by a user keploy.yml regex pattern or
	// barred by a declared clock rule; also drop fields already governed by
	// m.Spec.Clocks so learned clocks are not duplicated into ReqBodyNoise.
	for kPath := range mocknoise.StripBodyPrefix(detected) {
		if pats, ok := n.body.Patterns(kPath); ok && len(pats) > 0 {
			return nil, false
		}
		if k.noiseBarred("body." + kPath) {
			return nil, false
		}
		if _, isClock := clockLegacy["body."+kPath]; isClock {
			delete(detected, "body."+kPath)
			delete(detected, kPath)
		}
	}
	if len(detected) == 0 {
		return nil, false
	}

	known := n.noiseEngine.KnownNoise(m, n.userBodyNoiseRaw)
	var valIsNoise func(string) bool
	if nc := util.NewNoiseChecker(m.Noise); nc != nil {
		valIsNoise = nc.IsNoisy
	}

	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
		if !verifyJSONDetectedDynamicOnly(recBody, input.body, known, detected, k, valIsNoise, opts) {
			return nil, false
		}
	case isFormURLEncoded(r.Header):
		if !verifyFormDetectedDynamicOnly(string(recBody), string(input.body), known, detected, k, valIsNoise, opts) {
			return nil, false
		}
	default:
		return nil, false
	}

	// Re-verify with strictKnown by attaching detected paths ONLY to a shallow
	// copy's Spec.ReqBodyNoise (leaving user n.body and clock rules untouched)
	// so every user regex pattern, camelCase/suffix rule, clock rule, and
	// redaction still fails closed authoritatively.
	mMerged := *m
	mMerged.Spec.ReqBodyNoise = mergeReqBodyNoise(m.Spec.ReqBodyNoise, detected)
	nVerify := n
	nVerify.unmaskMarks = false
	kMerged := newStrictKnown(&mMerged, nVerify, nil)
	kMerged.envCtx = ctx
	if len(kMerged.bodyDiffs(r, input)) > 0 {
		return nil, false
	}

	return detected, true
}

func isNoiseDetectDynamicScalar(path, recStr, liveStr string, opts dynamicval.Options) bool {
	callOpts := opts
	callOpts.FieldName = path
	verdict, _, _ := dynamicval.MatchValueVerdict(recStr, liveStr, callOpts)
	return verdict == dynamicval.VerdictAppMinted
}

func verifyJSONDetectedDynamicOnly(recBody, liveBody []byte, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options) bool {
	recVal, ok := decodeJSONDoc(recBody)
	if !ok {
		return false
	}
	liveVal, ok := decodeJSONDoc(liveBody)
	if !ok {
		return false
	}
	matchedAny := false
	ok = walkJSONDynamicOnly("", "", recVal, liveVal, known, detected, k, valIsNoise, opts, 0, &matchedAny)
	return ok && matchedAny
}

func isPathKnownNoise(exactPath, legacyPath string, rec, live any, known map[string][]string, k strictKnown) bool {
	if legacyPath != "" {
		if k.n.body.Covers(legacyPath, scalarText(rec), isScalar(rec)) &&
			k.n.body.Covers(legacyPath, scalarText(live), isScalar(live)) {
			return true
		}
		if pats, ok := known[legacyPath]; ok && len(pats) == 0 {
			return true
		}
	}
	if exactPath != "" && k.learnedAt("body."+exactPath, "body."+legacyPath) {
		return true
	}
	return false
}

func isPathDetected(path string, detected map[string][]string) bool {
	if len(detected) == 0 || path == "" {
		return false
	}
	if _, ok := detected["body."+path]; ok {
		return true
	}
	if _, ok := detected[path]; ok {
		return true
	}
	return false
}

func walkJSONDynamicOnly(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options, depth int, matchedAny *bool) bool {
	if depth > maxNoiseDetectDepth {
		return false
	}
	if isPathKnownNoise(exactPath, legacyPath, rec, live, known, k) {
		return true
	}
	switch rv := rec.(type) {
	case map[string]any:
		lv, ok := live.(map[string]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		for key, rChild := range rv {
			lChild, exists := lv[key]
			if !exists {
				return false
			}
			childExact := key
			if exactPath != "" {
				childExact = exactPath + "." + key
			}
			childLegacy := key
			if legacyPath != "" {
				childLegacy = legacyPath + "." + key
			}
			if !walkJSONDynamicOnly(childExact, childLegacy, rChild, lChild, known, detected, k, valIsNoise, opts, depth+1, matchedAny) {
				return false
			}
		}
		return true
	case []any:
		lv, ok := live.([]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		for i := range rv {
			elemExact := exactPath + "[" + strconv.Itoa(i) + "]"
			elemLegacy := legacyPath + "[]"
			if !walkJSONDynamicOnly(elemExact, elemLegacy, rv[i], lv[i], known, detected, k, valIsNoise, opts, depth+1, matchedAny) {
				return false
			}
		}
		return true
	case string:
		lv, ok := live.(string)
		if !ok {
			return false
		}
		if rv == lv {
			return true
		}
		if valIsNoise != nil && valIsNoise(rv) {
			return true
		}
		if !isPathDetected(legacyPath, detected) {
			return false
		}
		if !isNoiseDetectDynamicScalar(exactPath, rv, lv, opts) {
			return false
		}
		*matchedAny = true
		return true
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() || sameScalar(rv, lv) {
			return true
		}
		if valIsNoise != nil && valIsNoise(rv.String()) {
			return true
		}
		if !isPathDetected(legacyPath, detected) {
			return false
		}
		if !isNoiseDetectDynamicScalar(exactPath, rv.String(), lv.String(), opts) {
			return false
		}
		*matchedAny = true
		return true
	case bool:
		lv, ok := live.(bool)
		if !ok {
			return false
		}
		// Never auto-learn boolean flips (e.g. active: true -> false).
		return rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func verifyFormDetectedDynamicOnly(recRaw, liveRaw string, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options) bool {
	recQ, err := url.ParseQuery(recRaw)
	if err != nil {
		return false
	}
	liveQ, err := url.ParseQuery(liveRaw)
	if err != nil {
		return false
	}
	if len(recQ) != len(liveQ) {
		return false
	}
	matchedAny := false
	for key, rVals := range recQ {
		lVals, ok := liveQ[key]
		if !ok || len(rVals) != len(lVals) {
			return false
		}
		for i := range rVals {
			if rVals[i] == lVals[i] {
				continue
			}
			if isPathKnownNoise(key, key, rVals[i], lVals[i], known, k) {
				continue
			}
			if valIsNoise != nil && valIsNoise(rVals[i]) {
				continue
			}
			if !isPathDetected(key, detected) {
				return false
			}
			if !isNoiseDetectDynamicScalar(key, rVals[i], lVals[i], opts) {
				return false
			}
			matchedAny = true
		}
	}
	return matchedAny
}

// collapseClockArrayIndices replaces numeric array indices like [0] with [] to
// match mocknoise's wildcard ReqBodyNoise keys.
func collapseClockArrayIndices(path string) string {
	if !strings.ContainsRune(path, '[') {
		return path
	}
	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); {
		if path[i] == '[' {
			end := strings.IndexByte(path[i+1:], ']')
			if end > 0 {
				allDigits := true
				for j := i + 1; j < i+1+end; j++ {
					if path[j] < '0' || path[j] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					b.WriteString("[]")
					i += end + 2
					continue
				}
			}
		}
		b.WriteByte(path[i])
		i++
	}
	return b.String()
}

func hasExactHostAndLoginFit(fits []*models.Mock, input *req, live destination, n strictNoise) bool {
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if sameDestination(live, recordedDestination(m)) && len(loginHeaderDiffsFor(input, m, n)) == 0 {
			return true
		}
	}
	return false
}

// betterNoiseDetectCandidatesForWeakStrictFits returns noise-detection
// candidates that strictly outrank every weak strictFits candidate on host or
// login-header identity:
//   - If strictFits has NO same-host candidate (e.g. a previously learned
//     session mock from Host B matched), any same-host noise-detect candidate
//     (Host A's unlearned recording) wins.
//   - If strictFits has same-host candidates none of which match the live
//     caller's login headers (e.g. Bob's previously learned session mock
//     matched Alice's call), any same-host + exact-login noise-detect candidate
//     (Alice's unlearned recording) wins.
func betterNoiseDetectCandidatesForWeakStrictFits(strictFits []*models.Mock, ndCands []strictNoiseDetectCandidate, input *req, live destination, n strictNoise) []strictNoiseDetectCandidate {
	if len(ndCands) == 0 {
		return nil
	}
	strictHasSameHost := false
	for _, m := range strictFits {
		if m != nil && m.Spec.HTTPReq != nil && sameDestination(live, recordedDestination(m)) {
			strictHasSameHost = true
			break
		}
	}
	var better []strictNoiseDetectCandidate
	for _, c := range ndCands {
		if c.mock == nil || c.mock.Spec.HTTPReq == nil {
			continue
		}
		if !sameDestination(live, recordedDestination(c.mock)) {
			continue
		}
		if !strictHasSameHost {
			better = append(better, c)
			continue
		}
		if len(loginHeaderDiffsFor(input, c.mock, n)) == 0 {
			better = append(better, c)
		}
	}
	return better
}

// strictServeNoiseDetectFits ranks --mock-noise-detection candidates (own test
// first -> same host first -> header/login ranking -> fewest learned fields
// within the winning host+login tier -> recorded order), partitions
// ConsumeCursorSaturate groups by destination and login headers before cursor
// selection, claims the winner passing detectedNoise (suppressed when an
// absent-header excusal was used), and emits at most one Info notice per test
// set naming learned field paths (never raw values).
func (h *HTTP) strictServeNoiseDetectFits(ctx context.Context, input *req, live destination, cands []strictNoiseDetectCandidate, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	if len(cands) == 0 {
		return nil, nil, false, nil
	}
	detectedByMock := make(map[*models.Mock]map[string][]string, len(cands))
	fits := make([]*models.Mock, 0, len(cands))
	for _, c := range cands {
		detectedByMock[c.mock] = c.detected
		fits = append(fits, c.mock)
	}
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	if own != nil {
		var ownFits []*models.Mock
		for _, m := range fits {
			if own(m) {
				ownFits = append(ownFits, m)
			}
		}
		if len(ownFits) > 0 {
			fits = ownFits
		}
	}
	// Same host always comes first (before login headers or fewest learned fields).
	var sameHostFits []*models.Mock
	for _, m := range fits {
		if sameDestination(live, recordedDestination(m)) {
			sameHostFits = append(sameHostFits, m)
		}
	}
	if len(sameHostFits) > 0 {
		fits = sameHostFits
	}
	// Rank by header & login-token equality/pairing BEFORE choosing fewest
	// newly-learned fields so an exact login-token match needing 2 dynamic
	// fields is never dropped in favor of a mismatched-token recording needing 1.
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	if len(fits) > 1 {
		topRef := fits[0]
		topDest := recordedDestination(topRef)
		topGroup := make([]*models.Mock, 0, len(fits))
		for _, m := range fits {
			if sameDestination(recordedDestination(m), topDest) && sameLoginHeaderValues(m, topRef, n) {
				topGroup = append(topGroup, m)
			}
		}
		if len(topGroup) > 1 {
			minFields := len(detectedByMock[topGroup[0]])
			for _, m := range topGroup[1:] {
				if k := len(detectedByMock[m]); k < minFields {
					minFields = k
				}
			}
			fewest := make([]*models.Mock, 0, len(topGroup))
			for _, m := range topGroup {
				if len(detectedByMock[m]) == minFields {
					fewest = append(fewest, m)
				}
			}
			fits = fewest
		} else if len(topGroup) == 1 {
			fits = topGroup
		}
	}
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	baseMember := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if strictFitsMock(ctx, input, live, m, n) {
			return true
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		_, ok := strictNoiseDetectMatchesMock(ctx, input, live, m, n, opts)
		return ok
	}

	var (
		picked *models.Mock
		commit func()
	)
	if statefulMocks && fits[0].TestModeInfo.Consume == models.ConsumeCursorSaturate {
		_, exactSeq := integrations.SequenceViewOf(mockDb)
		cs, hasCursor := mockDb.(integrations.MockCursor)
		// Partition by destination and login-header values before
		// strictCursorPick so login-header ranking is preserved instead of
		// being re-sorted by recording timestamp.
		remaining := fits
		pickedFromGroup := false
		for len(remaining) > 0 {
			chosenRef := remaining[0]
			chosenDest := recordedDestination(chosenRef)
			sameGroup := make([]*models.Mock, 0, len(remaining))
			var otherGroup []*models.Mock
			for _, m := range remaining {
				if sameDestination(recordedDestination(m), chosenDest) && sameLoginHeaderValues(m, chosenRef, n) {
					sameGroup = append(sameGroup, m)
				} else {
					otherGroup = append(otherGroup, m)
				}
			}
			if !exactSeq && hasCursor && len(otherGroup) > 0 {
				hasUnserved := false
				for _, m := range sameGroup {
					if m.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) == 0 {
						hasUnserved = true
						break
					}
				}
				if !hasUnserved {
					var sameDestOther []*models.Mock
					otherHasUnserved := false
					for _, m := range otherGroup {
						if !sameDestination(recordedDestination(m), chosenDest) {
							continue
						}
						sameDestOther = append(sameDestOther, m)
						if m.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) == 0 {
							otherHasUnserved = true
						}
					}
					if otherHasUnserved {
						remaining = sameDestOther
						continue
					}
					if !hasExactLoginMatch(input, chosenRef) && len(sameDestOther) > 0 {
						sameDest := make([]*models.Mock, 0, len(sameGroup)+len(sameDestOther))
						sameDest = append(sameDest, sameGroup...)
						sameDest = append(sameDest, sameDestOther...)
						sort.SliceStable(sameDest, func(i, j int) bool {
							ti, tj := sameDest[i].Spec.ReqTimestampMock, sameDest[j].Spec.ReqTimestampMock
							if !ti.Equal(tj) {
								return ti.Before(tj)
							}
							return sameDest[i].Name < sameDest[j].Name
						})
						picked = sameDest[len(sameDest)-1]
						pickedFromGroup = true
						break
					}
				}
			}
			groupMember := func(m *models.Mock) bool {
				return sameDestination(recordedDestination(m), chosenDest) && sameLoginHeaderValues(m, chosenRef, n) && baseMember(m)
			}
			picked, commit, answered = h.strictCursorPickURL(sameGroup, own, mockDb, statefulMocks, n.url, groupMember)
			if answered == nil {
				pickedFromGroup = true
				break
			}
			remaining = otherGroup
		}
		if !pickedFromGroup && !exactSeq {
			picked, commit, answered = h.strictCursorPickURL(fits, own, mockDb, statefulMocks, n.url, baseMember)
		}
	} else {
		picked, commit, answered = h.strictCursorPickURL(fits, own, mockDb, statefulMocks, n.url, baseMember)
	}
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}

	// Suppress ReqBodyNoise persistence whenever an excused absent header was
	// relied upon (honoring ServedWithHeaderExcusal contract before h.claim
	// writes consumedList/consumedPersistent).
	var excAbsentNames []models.ExcusedAbsentHeader
	if n.absentNames != nil || !n.effectiveAbsentBucket(ctx).Empty() {
		excAbsentNames = excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx))
	}
	claimDetected := detectedByMock[picked]
	if len(excAbsentNames) > 0 {
		claimDetected = nil
	}

	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == "GET" || input.method == "HEAD") {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb, claimDetected, nil)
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
	if n.absentNames != nil && len(excAbsentNames) > 0 {
		n.absentNames.RecordExcusedAbsentHeaderNames(picked, excAbsentNames)
	}
	if commit != nil {
		commit()
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	if len(claimDetected) > 0 {
		if _, dry := mockDb.(answeredOnly); !dry {
			h.emitNoiseDetectNoticeOnce(mockDb, input, served, claimDetected)
		}
	}
	return served, nil, false, nil
}

// emitNoiseDetectNoticeOnce emits at most one Info notice per set when a
// recording is served via --mock-noise-detection (naming field paths only,
// never request values). Dry-match / moved heldScope stores return nil from
// headerPreferencePairsFor and emit nothing.
func (h *HTTP) emitNoiseDetectNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock, detected map[string][]string) {
	if h.Logger == nil || len(detected) == 0 {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	route := noticeRouteKey(input, served)
	if pairs == nil || !pairs.EmitNoticeOnce("noise_detect:"+route) {
		return
	}
	fields := make([]string, 0, len(detected))
	for k := range detected {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	h.Logger.Info("http: learned dynamic request-body noise under --mock-noise-detection",
		zap.String("route", route),
		zap.Strings("fields", fields))
}

type strictValueNoiseCandidate struct {
	cand        strictNoiseDetectCandidate
	changedVals map[string]any // exactPath -> live scalar (string or json.Number)
}

// strictNoiseDetectValueFits runs ONLY when --mock-noise-detection is ON,
// --mock-noise-strict is OFF, and strict matching (including dynamicval and
// last-door) would otherwise refuse the call. It serves and persists
// ReqBodyNoise for JSON/form body value-only differences when:
//   - method, path, query, destination, WHO/auth and request-meaning headers,
//     and clocks match strictly;
//   - structure, keys, array lengths, and scalar types match strictly (never
//     boolean flips, never JWT/identity/WHO body fields, never regex-guarded
//     or clock-barred paths);
//   - no differing field's live value equals a known recorded value at that
//     field in another recording on the same route (no cross-recording mix-up);
//   - cardinality holds: either exactly one recording it can mean, or several
//     unused recordings that all belong to the open test and differ in the
//     exact same field set (served in recorded order).
func strictNoiseDetectValueFits(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
) ([]strictNoiseDetectCandidate, error) {
	if input == nil || input.url == nil || len(input.body) == 0 || len(input.body) > maxNoiseDetectBodyBytes {
		return nil, nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil, nil
	}

	sieve := newStrictSieve(input, n)
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	hasEnv := envrewrite.Active(ctx)
	cs, hasCursor := mockDb.(integrations.MockCursor)
	seen := make(map[*models.Mock]struct{}, len(pool))
	var rawCands []strictValueNoiseCandidate

	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
			if cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) > 0 {
				continue
			}
		}
		cand := sieve.mayBe(m)
		if !cand && hasEnv {
			cand = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if !cand {
			continue
		}
		detected, changedVals, ok := strictNoiseDetectValueMatchesMock(ctx, input, live, m, n, baseOpts)
		if !ok || len(detected) == 0 || len(changedVals) == 0 {
			continue
		}
		rawCands = append(rawCands, strictValueNoiseCandidate{
			cand:        strictNoiseDetectCandidate{mock: m, detected: detected},
			changedVals: changedVals,
		})
	}
	if len(rawCands) == 0 {
		return nil, nil
	}

	// Filter out any candidate where a differing field's live value is already
	// a known recorded value at that field in another recording on the same
	// route (swapamt / cross-recording mix-up guard).
	routeOthers := collectSameRouteRecordedHTTPMocks(ctx, input, pool, mockDb, n)
	filtered := make([]strictNoiseDetectCandidate, 0, len(rawCands))
	for _, rc := range rawCands {
		if hasKnownRecordedValueAtField(rc.cand.mock, rc.changedVals, routeOthers) {
			continue
		}
		filtered = append(filtered, rc.cand)
	}
	if len(filtered) == 0 {
		return nil, nil
	}

	// Narrow to open-test recordings first when any exist.
	eligible := filtered
	if own != nil {
		var owned []strictNoiseDetectCandidate
		for _, c := range eligible {
			if own(c.mock) {
				owned = append(owned, c)
			}
		}
		if len(owned) > 0 {
			eligible = owned
		}
	}
	// Prefer same-destination candidates when any exist.
	var sameDest []strictNoiseDetectCandidate
	for _, c := range eligible {
		if sameDestination(live, recordedDestination(c.mock)) {
			sameDest = append(sameDest, c)
		}
	}
	if len(sameDest) > 0 {
		eligible = sameDest
	}
	// Narrow to fewest differing fields.
	minDiffs := len(eligible[0].detected)
	for _, c := range eligible[1:] {
		if len(c.detected) < minDiffs {
			minDiffs = len(c.detected)
		}
	}
	var best []strictNoiseDetectCandidate
	for _, c := range eligible {
		if len(c.detected) == minDiffs {
			best = append(best, c)
		}
	}
	if len(best) == 1 {
		return best, nil
	}
	// Multiple candidates: allowed ONLY when all belong to the open test, are
	// unused (filtered above), and differ in the exact same set of fields.
	if own == nil {
		return nil, nil
	}
	ref := best[0].detected
	for _, c := range best {
		if !own(c.mock) || !sameDetectedFieldKeys(ref, c.detected) {
			return nil, nil
		}
	}
	return best, nil
}

func sameDetectedFieldKeys(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func strictNoiseDetectValueMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, baseOpts dynamicval.Options) (map[string][]string, map[string]any, bool) {
	r := m.Spec.HTTPReq
	if r == nil {
		return nil, nil, false
	}
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return nil, nil, false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return nil, nil, false
	}
	recBody := recordedBody(r)
	if len(recBody) == 0 || len(recBody) > maxNoiseDetectBodyBytes {
		return nil, nil, false
	}
	detected, comparable := n.noiseEngine.Detect(m, input.body, n.userBodyNoiseRaw)
	if !comparable || len(detected) == 0 {
		return nil, nil, false
	}
	clockLegacy := make(map[string]struct{}, len(k.clocks))
	for cp := range k.clocks {
		clockLegacy[cp] = struct{}{}
		clockLegacy[collapseClockArrayIndices(cp)] = struct{}{}
	}
	for kPath := range mocknoise.StripBodyPrefix(detected) {
		if pats, ok := n.body.Patterns(kPath); ok && len(pats) > 0 {
			return nil, nil, false
		}
		if k.noiseBarred("body." + kPath) {
			return nil, nil, false
		}
		if _, isClock := clockLegacy["body."+kPath]; isClock {
			delete(detected, "body."+kPath)
			delete(detected, kPath)
		}
	}
	if len(detected) == 0 {
		return nil, nil, false
	}

	known := n.noiseEngine.KnownNoise(m, n.userBodyNoiseRaw)
	var valIsNoise func(string) bool
	if nc := util.NewNoiseChecker(m.Noise); nc != nil {
		valIsNoise = nc.IsNoisy
	}
	changedVals := make(map[string]any, len(detected))
	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
		if !verifyJSONValueOnly(recBody, input.body, known, detected, k, valIsNoise, baseOpts, changedVals) {
			return nil, nil, false
		}
	case isFormURLEncoded(r.Header):
		if !verifyFormValueOnly(string(recBody), string(input.body), known, detected, k, valIsNoise, baseOpts, changedVals) {
			return nil, nil, false
		}
	default:
		return nil, nil, false
	}
	if len(changedVals) == 0 {
		return nil, nil, false
	}

	// Re-verify with strictKnown by attaching detected paths ONLY to a shallow
	// copy's Spec.ReqBodyNoise so user regex patterns, clocks, and redactions
	// remain authoritative.
	mMerged := *m
	mMerged.Spec.ReqBodyNoise = mergeReqBodyNoise(m.Spec.ReqBodyNoise, detected)
	nVerify := n
	nVerify.unmaskMarks = false
	kMerged := newStrictKnown(&mMerged, nVerify, nil)
	kMerged.envCtx = ctx
	if len(kMerged.bodyDiffs(r, input)) > 0 {
		return nil, nil, false
	}
	return detected, changedVals, true
}

func isNoiseLearnBlockedKey(path string) bool {
	leaf := path
	if idx := strings.LastIndexByte(leaf, '.'); idx >= 0 {
		leaf = leaf[idx+1:]
	}
	if idx := strings.IndexByte(leaf, '['); idx >= 0 {
		leaf = leaf[:idx]
	}
	leaf = strings.ToLower(strings.TrimSpace(leaf))
	if leaf == "" {
		return false
	}
	if mismatch.IsSensitiveKey(leaf) {
		return true
	}
	switch leaf {
	case "user", "userid", "user_id", "username", "user_name",
		"account", "accountid", "account_id",
		"tenant", "tenantid", "tenant_id",
		"org", "orgid", "org_id", "organization", "organization_id",
		"owner", "owner_id", "email", "e_mail",
		"role", "roles", "scope", "scopes", "permission", "permissions",
		"principal", "subject", "sub", "actor", "caller", "identity", "login",
		"member_id", "assertion", "client", "clientid", "client_id":
		return true
	}
	return false
}

func looksLikeJWTString(s string) bool {
	if len(s) < 20 || !strings.HasPrefix(s, "eyJ") {
		return false
	}
	return strings.Count(s, ".") == 2
}

func verifyJSONValueOnly(recBody, liveBody []byte, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, changedVals map[string]any) bool {
	recVal, ok := decodeJSONDoc(recBody)
	if !ok {
		return false
	}
	liveVal, ok := decodeJSONDoc(liveBody)
	if !ok {
		return false
	}
	return walkJSONValueOnly("", "", recVal, liveVal, known, detected, k, valIsNoise, baseOpts, 0, changedVals)
}

func walkJSONValueOnly(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, depth int, changedVals map[string]any) bool {
	if depth > maxNoiseDetectDepth {
		return false
	}
	if isPathKnownNoise(exactPath, legacyPath, rec, live, known, k) {
		return true
	}
	switch rv := rec.(type) {
	case map[string]any:
		lv, ok := live.(map[string]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		for key, rChild := range rv {
			lChild, exists := lv[key]
			if !exists {
				return false
			}
			childExact := key
			if exactPath != "" {
				childExact = exactPath + "." + key
			}
			childLegacy := key
			if legacyPath != "" {
				childLegacy = legacyPath + "." + key
			}
			if !walkJSONValueOnly(childExact, childLegacy, rChild, lChild, known, detected, k, valIsNoise, baseOpts, depth+1, changedVals) {
				return false
			}
		}
		return true
	case []any:
		lv, ok := live.([]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		for i := range rv {
			elemExact := exactPath + "[" + strconv.Itoa(i) + "]"
			elemLegacy := legacyPath + "[]"
			if !walkJSONValueOnly(elemExact, elemLegacy, rv[i], lv[i], known, detected, k, valIsNoise, baseOpts, depth+1, changedVals) {
				return false
			}
		}
		return true
	case string:
		lv, ok := live.(string)
		if !ok {
			return false
		}
		if rv == lv {
			return true
		}
		if valIsNoise != nil && valIsNoise(rv) {
			return true
		}
		if !isPathDetected(legacyPath, detected) || isNoiseLearnBlockedKey(exactPath) {
			return false
		}
		if looksLikeJWTString(rv) || looksLikeJWTString(lv) {
			return false
		}
		if baseOpts.IsKnownValue != nil && (baseOpts.IsKnownValue(rv) || baseOpts.IsKnownValue(lv)) {
			return false
		}
		changedVals[exactPath] = lv
		return true
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() || sameScalar(rv, lv) {
			return true
		}
		if valIsNoise != nil && valIsNoise(rv.String()) {
			return true
		}
		if !isPathDetected(legacyPath, detected) || isNoiseLearnBlockedKey(exactPath) {
			return false
		}
		if baseOpts.IsKnownValue != nil && (baseOpts.IsKnownValue(rv.String()) || baseOpts.IsKnownValue(lv.String())) {
			return false
		}
		changedVals[exactPath] = lv
		return true
	case bool:
		lv, ok := live.(bool)
		return ok && rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func verifyFormValueOnly(recRaw, liveRaw string, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, changedVals map[string]any) bool {
	recQ, err := url.ParseQuery(recRaw)
	if err != nil {
		return false
	}
	liveQ, err := url.ParseQuery(liveRaw)
	if err != nil {
		return false
	}
	if len(recQ) != len(liveQ) {
		return false
	}
	for key, rVals := range recQ {
		lVals, ok := liveQ[key]
		if !ok || len(rVals) != len(lVals) {
			return false
		}
		for i := range rVals {
			if rVals[i] == lVals[i] {
				continue
			}
			if isPathKnownNoise(key, key, rVals[i], lVals[i], known, k) {
				continue
			}
			if valIsNoise != nil && valIsNoise(rVals[i]) {
				continue
			}
			if !isPathDetected(key, detected) || isNoiseLearnBlockedKey(key) {
				return false
			}
			if looksLikeJWTString(rVals[i]) || looksLikeJWTString(lVals[i]) {
				return false
			}
			if baseOpts.IsKnownValue != nil && (baseOpts.IsKnownValue(rVals[i]) || baseOpts.IsKnownValue(lVals[i])) {
				return false
			}
			changedVals[key] = lVals[i]
		}
	}
	return len(changedVals) > 0
}

func collectSameRouteRecordedHTTPMocks(ctx context.Context, input *req, pool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise) []*models.Mock {
	if input == nil || input.url == nil {
		return nil
	}
	maskedLivePath := maskedExactPath(input.url.Path, n.url)
	seen := make(map[string]struct{}, len(pool))
	var out []*models.Mock
	add := func(m *models.Mock) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return
		}
		mp, _ := recordedStrictURL(m)
		if maskedExactPath(mp, n.url) != maskedLivePath {
			return
		}
		key := m.Name
		if key != "" {
			if _, dup := seen[key]; dup {
				return
			}
			seen[key] = struct{}{}
		}
		out = append(out, m)
	}
	for _, m := range pool {
		add(m)
	}
	if mockDb != nil {
		visit := func(name string, load func() (*models.Mock, error)) bool {
			if ctx.Err() != nil {
				return false
			}
			if name != "" {
				if _, dup := seen[name]; dup {
					return true
				}
			}
			m, err := load()
			if err == nil && m != nil {
				add(m)
			}
			return true
		}
		if whole, err := integrations.RangeAllRecordedSet(mockDb, visit); err == nil && whole {
			return out
		}
		_, _ = integrations.RangeRecordedSet(mockDb, models.HTTP, visit)
	}
	return out
}

func hasKnownRecordedValueAtField(self *models.Mock, changedVals map[string]any, routeOthers []*models.Mock) bool {
	if len(changedVals) == 0 || len(routeOthers) == 0 {
		return false
	}
	for _, other := range routeOthers {
		if other == nil || other == self || (self != nil && self.Name != "" && other.Name == self.Name) || other.Spec.HTTPReq == nil {
			continue
		}
		body := recordedBody(other.Spec.HTTPReq)
		if len(body) == 0 || len(body) > maxNoiseDetectBodyBytes {
			continue
		}
		if pkg.IsJSON(body) {
			doc, ok := decodeJSONDoc(body)
			if !ok {
				continue
			}
			for path, liveVal := range changedVals {
				if recVal, found := lookupJSONExactPath(doc, path); found && sameJSONOrStringScalar(recVal, liveVal) {
					return true
				}
			}
		} else if isFormURLEncoded(other.Spec.HTTPReq.Header) {
			q, err := url.ParseQuery(string(body))
			if err != nil {
				continue
			}
			for path, liveVal := range changedVals {
				lvStr, ok := liveVal.(string)
				if !ok {
					continue
				}
				for _, rv := range q[path] {
					if rv == lvStr {
						return true
					}
				}
			}
		}
	}
	return false
}

func sameJSONOrStringScalar(recVal, liveVal any) bool {
	switch lv := liveVal.(type) {
	case string:
		rv, ok := recVal.(string)
		return ok && rv == lv
	case json.Number:
		rv, ok := recVal.(json.Number)
		return ok && (rv.String() == lv.String() || sameScalar(rv, lv))
	default:
		return false
	}
}

func lookupJSONExactPath(doc any, exactPath string) (any, bool) {
	cur := doc
	i := 0
	for i < len(exactPath) {
		switch exactPath[i] {
		case '.':
			i++
		case '[':
			end := strings.IndexByte(exactPath[i+1:], ']')
			if end <= 0 {
				return nil, false
			}
			idx, err := strconv.Atoi(exactPath[i+1 : i+1+end])
			if err != nil || idx < 0 {
				return nil, false
			}
			arr, ok := cur.([]any)
			if !ok || idx >= len(arr) {
				return nil, false
			}
			cur = arr[idx]
			i += end + 2
		default:
			j := i
			for j < len(exactPath) && exactPath[j] != '.' && exactPath[j] != '[' {
				j++
			}
			key := exactPath[i:j]
			obj, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			next, exists := obj[key]
			if !exists {
				return nil, false
			}
			cur = next
			i = j
		}
	}
	return cur, true
}

// learnedNoiseForExactPick returns any body field paths that were already
// learned into n.noiseEngine's in-memory route cache by an earlier call in the
// same replay, were actually relied upon to excuse a body difference on picked
// in Exact Door, and are not yet persisted on picked.Spec.ReqBodyNoise.
// Identical requests (no body diff without n.noiseEngine) return nil so calls
// that did not drift never receive spurious marks.
func learnedNoiseForExactPick(ctx context.Context, picked *models.Mock, input *req, n strictNoise) map[string][]string {
	if picked == nil || picked.Spec.HTTPReq == nil || input == nil || len(input.body) == 0 {
		return nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil
	}
	nNoEngine := n
	nNoEngine.noiseEngine = nil
	kNoEngine := newStrictKnown(picked, nNoEngine, nil)
	kNoEngine.envCtx = ctx
	diffs := kNoEngine.bodyDiffs(picked.Spec.HTTPReq, input)
	if len(diffs) == 0 {
		return nil
	}
	if n.absentNames != nil || !n.effectiveAbsentBucket(ctx).Empty() {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			return nil
		}
	}
	known := n.noiseEngine.KnownNoise(picked, n.userBodyNoiseRaw)
	if len(known) == 0 {
		return nil
	}
	var out map[string][]string
	for _, d := range diffs {
		p := d.diff.Path
		if !strings.HasPrefix(p, "body.") {
			continue
		}
		bare := strings.TrimPrefix(p, "body.")
		legacy := collapseClockArrayIndices(bare)
		if _, inKnown := known[legacy]; !inKnown {
			if _, inKnownBare := known[bare]; !inKnownBare {
				continue
			}
		}
		fullKey := "body." + legacy
		if _, exists := picked.Spec.ReqBodyNoise[fullKey]; exists {
			continue
		}
		if _, exists := picked.Spec.ReqBodyNoise[legacy]; exists {
			continue
		}
		if out == nil {
			out = make(map[string][]string, len(diffs))
		}
		out[fullKey] = nil
	}
	return out
}
