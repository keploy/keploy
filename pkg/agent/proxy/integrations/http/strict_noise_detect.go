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
	// Explicit --mock-noise-detection learns dynamic fields even under scoped
	// mock replay; only unmarked/unlearned default replay enforces byte equality.
	baseOpts.MockReplay = false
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
		opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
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
	if (mismatch.LooksLikeSecretValue(recStr) && !looksLikeJWTString(recStr)) ||
		(mismatch.LooksLikeSecretValue(liveStr) && !looksLikeJWTString(liveStr)) {
		return false
	}
	callOpts := opts
	callOpts.FieldName = path
	verdict, kind, _ := dynamicval.MatchValueVerdict(recStr, liveStr, callOpts)
	return verdict == dynamicval.VerdictAppMinted || (verdict == dynamicval.VerdictUnclear && kind == dynamicval.KindMeasured)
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
func (h *HTTP) strictServeNoiseDetectFits(ctx context.Context, input *req, live destination, cands []strictNoiseDetectCandidate, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool, memberMatch func(*models.Mock) bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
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
	fits, outsidePins := filterOutsideToInsideClockFitsWithPins(ctx, input, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, _, _ = h.filterLoginWallFits(ctx, input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	// Rank by header & login-token equality/pairing BEFORE choosing fewest
	// newly-learned fields so an exact login-token match needing 2 dynamic
	// fields is never dropped in favor of a mismatched-token recording needing 1.
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}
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
	// Explicit --mock-noise-detection learns dynamic fields even under scoped
	// mock replay; only unmarked/unlearned default replay enforces byte equality.
	baseOpts.MockReplay = false
	baseMember := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if strictFitsMock(ctx, input, live, m, n) {
			return true
		}
		if memberMatch != nil {
			return memberMatch(m)
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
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
	if len(excAbsentNames) > 0 || (memberMatch != nil && (picked.TestModeInfo.Concurrent || hasHeaderFallbackDiff(input, live, picked, n))) {
		claimDetected = nil
	}

	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == "GET" || input.method == "HEAD") && !mockHasDifferingLoginHeader(input, picked, n) {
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
	if _, dry := mockDb.(answeredOnly); !dry {
		if st := servedInReplayFor(mockDb); st != nil {
			st.recordServedWithDateSig(picked.Name, liveReadDateSignature(input))
		}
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
	commitOutsideClockPinForServed(mockDb, outsidePins, picked)
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	if len(claimDetected) > 0 {
		if _, dry := mockDb.(answeredOnly); !dry {
			h.emitNoiseDetectNoticeOnce(mockDb, input, served, claimDetected)
		}
	}
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, served, n)
	return served, nil, false, nil
}

// emitNoiseDetectNoticeOnce emits at most one Info notice per set when a
// recording is served via --mock-noise-detection (naming field paths only,
// never request values). Dry-match / moved heldScope stores return nil from
// headerPreferencePairsFor and emit nothing.
func (h *HTTP) emitNoiseDetectNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock, detected map[string][]string) {
	if len(detected) == 0 {
		return
	}
	fields := make([]string, 0, len(detected))
	for k := range detected {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	if h.Logger == nil {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	route := noticeRouteKey(input, served)
	if pairs == nil || !pairs.EmitNoticeOnce("noise_detect:"+route) {
		return
	}
	h.Logger.Info("http: learned dynamic request-body noise under --mock-noise-detection",
		zap.String("route", route),
		zap.Strings("fields", fields))
}

type changedScalarPair struct {
	rec  any
	live any
}

type strictValueNoiseCandidate struct {
	cand        strictNoiseDetectCandidate
	changedVals map[string][]changedScalarPair // exactPath -> all differing (rec, live) scalar pairs
}

// isOutsideOpenTestForNoiseLearn reports whether the current call is outside
// any open test, honoring both outsideTestPinned(ctx) (default mode) and the
// exact SequenceView (sv.Test == "", even under KEPLOY_PROVEN=1).
func isOutsideOpenTestForNoiseLearn(ctx context.Context, mockDb integrations.MockMemDb) bool {
	if outsideCall, _ := outsideTestPinned(ctx); outsideCall {
		return true
	}
	if sv, exact := integrations.SequenceViewOf(mockDb); exact && sv.Test == "" {
		return true
	}
	return false
}

// strictNoiseDetectValueFits runs ONLY when --mock-noise-detection is ON,
// --mock-noise-strict is OFF, and strict matching (including dynamicval and
// last-door) would otherwise refuse the call. It serves and persists
// ReqBodyNoise for JSON/form body value-only differences when:
//   - the origin index is complete (neither IndexIncomplete nor SkippedBodies);
//   - method, path, query, destination, WHO/auth/identity headers, request-
//     meaning headers, and clocks match strictly;
//   - structure, keys, array lengths, and scalar types match strictly (never
//     boolean flips, never JWT/secret/identity/WHO body fields, never regex-
//     guarded or clock-barred paths, never inbound-request or known-answer
//     values);
//   - no differing field's live value equals a known recorded value at that
//     field in another recording on the same route (O(N) pre-indexed, fail-
//     closed on incomplete or errored scans);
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
) ([]strictNoiseDetectCandidate, func(*models.Mock) bool, error) {
	if input == nil || input.url == nil || len(input.body) == 0 || len(input.body) > maxNoiseDetectBodyBytes {
		return nil, nil, nil
	}
	if own == nil {
		return nil, nil, nil
	}
	if isOutsideOpenTestForNoiseLearn(ctx, mockDb) {
		return nil, nil, nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil, nil, nil
	}
	baseOpts, _, inboundIdx := httpDynamicValOptions(mockDb)
	if baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0 {
		return nil, nil, nil
	}

	sieve := newStrictSieve(input, n)
	hasEnv := envrewrite.Active(ctx)
	cs, hasCursor := mockDb.(integrations.MockCursor)
	servedTracker := servedInReplayFor(mockDb)
	seen := make(map[*models.Mock]struct{}, len(pool))
	var rawCands []strictValueNoiseCandidate

	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		// Value-only learning is restricted strictly to the open test's own
		// non-concurrent recordings; never serve or mutate a neighbour test's,
		// concurrent-shared, background, or outside-test recording.
		if !own(m) || m.TestModeInfo.Concurrent || integrations.InBackground(mockDb, m.Name) {
			continue
		}
		if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
			continue
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
			if cs.MockCursorIndex(servedKeyFor(m, true), 2) > 0 {
				continue
			}
		}
		cand := sieve.mayBe(m)
		if !cand && hasEnv {
			// Skip value-only learning when envrewrite rewrote the URL path.
			continue
		}
		if !cand {
			continue
		}
		detected, changedVals, ok := strictNoiseDetectValueMatchesMock(ctx, input, live, m, n, baseOpts, inboundIdx)
		if !ok || len(detected) == 0 || len(changedVals) == 0 {
			continue
		}
		rawCands = append(rawCands, strictValueNoiseCandidate{
			cand:        strictNoiseDetectCandidate{mock: m, detected: detected},
			changedVals: changedVals,
		})
	}
	if len(rawCands) == 0 {
		return nil, nil, nil
	}

	// Pre-index all same-route recorded HTTP mocks ONCE in O(N), failing closed
	// whenever the full-set scan is incomplete, errored, or canceled.
	routeOthers, complete, err := collectSameRouteRecordedHTTPMocks(ctx, input, pool, mockDb, n)
	if err != nil {
		return nil, nil, err
	}
	if !complete {
		return nil, nil, nil
	}
	routeIdx, idxComplete, err := buildSameRouteFieldIndex(ctx, routeOthers)
	if err != nil {
		return nil, nil, err
	}
	if !idxComplete {
		return nil, nil, nil
	}
	filtered := make([]strictNoiseDetectCandidate, 0, len(rawCands))
	for _, rc := range rawCands {
		if routeIdx.hasKnownOtherValue(rc.cand.mock, rc.changedVals) {
			continue
		}
		filtered = append(filtered, rc.cand)
	}
	if len(filtered) == 0 {
		return nil, nil, nil
	}

	// Every candidate is already verified to belong to the open test above.
	eligible := filtered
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
	sort.SliceStable(best, func(i, j int) bool {
		return recordedBefore(best[i].mock, best[j].mock)
	})
	memberMatch := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil || m.TestModeInfo.Concurrent || !own(m) {
			return false
		}
		detected, changedVals, ok := strictNoiseDetectValueMatchesMock(ctx, input, live, m, n, baseOpts, inboundIdx)
		return ok && len(detected) > 0 && !routeIdx.hasKnownOtherValue(m, changedVals)
	}
	if len(best) == 1 {
		if !own(best[0].mock) {
			return nil, nil, nil
		}
		return best, memberMatch, nil
	}
	// Multiple candidates: allowed ONLY when all belong to the open test, are
	// unused (filtered above), and differ in the exact same set of fields.
	ref := best[0].detected
	for _, c := range best {
		if !own(c.mock) || !sameDetectedFieldKeys(ref, c.detected) {
			return nil, nil, nil
		}
	}
	return best, memberMatch, nil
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

func isBlockedAuthOrIdentityHeader(lowerName string) bool {
	if models.IsRequestLoginHeader(lowerName) {
		return true
	}
	switch lowerName {
	case "authorization", "proxy-authorization", "cookie",
		"x-api-key", "x-auth-token",
		"x-forwarded-user", "x-remote-user", "x-auth-user", "x-amz-credential",
		"x-user-id", "x-tenant-id", "x-account-id", "x-org-id", "x-client-id":
		return true
	}
	return false
}

// hasHeaderFallbackDiff reports whether serving picked relied on any host,
// login-header, blocked auth/identity header, or non-meaning header fallback
// (ignoring host/content-length/keploy*/meaning/non-ranking headers).
func hasHeaderFallbackDiff(input *req, live destination, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if hasBlockedAuthOrIdentityHeaderDiff(input, m, n) || !sameDestination(live, recordedDestination(m)) {
		return true
	}
	c := headerRankCandidateFor(live, buildLiveHeaderLower(input.header), m, true, n)
	return c.HostChanged || c.ChangedValueCount > 0 || len(c.LoginDiffs) > 0
}

// hasBlockedAuthOrIdentityHeaderDiffRaw compares blocked auth/identity headers
// directly between a live http.Header and a recorded mock (used by query mark
// hints when no strictNoise struct is in scope).
func hasBlockedAuthOrIdentityHeaderDiffRaw(liveHdr map[string][]string, m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recKeys := make([]string, 0, len(m.Spec.HTTPReq.Header))
	for hk := range m.Spec.HTTPReq.Header {
		recKeys = append(recKeys, hk)
	}
	sort.Strings(recKeys)
	recAuth := make(map[string]string)
	for _, hk := range recKeys {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		if _, seen := recAuth[lk]; !seen {
			recAuth[lk] = m.Spec.HTTPReq.Header[hk]
		}
	}
	liveAuth := make(map[string][]string)
	for hk, vs := range liveHdr {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		liveAuth[lk] = append(liveAuth[lk], vs...)
	}
	checked := make(map[string]struct{}, len(recAuth)+len(liveAuth))
	for lk := range recAuth {
		checked[lk] = struct{}{}
	}
	for lk := range liveAuth {
		checked[lk] = struct{}{}
	}
	for lk := range checked {
		rv, inRec := recAuth[lk]
		lvs, inLive := liveAuth[lk]
		if inRec != inLive {
			return true
		}
		if !sameHeaderValue(lk, rv, lvs) {
			return true
		}
	}
	return false
}

// hasBlockedAuthOrIdentityHeaderDiff reports whether any WHO/auth/login header
// differs (changed value or one-sided presence) between recorded mock m and
// live input, unless explicitly covered by user header noise.
func hasBlockedAuthOrIdentityHeaderDiff(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if len(loginHeaderDiffsFor(input, m, n)) > 0 {
		return true
	}
	recKeys := make([]string, 0, len(m.Spec.HTTPReq.Header))
	for hk := range m.Spec.HTTPReq.Header {
		recKeys = append(recKeys, hk)
	}
	sort.Strings(recKeys)
	recAuth := make(map[string]string)
	for _, hk := range recKeys {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		if _, seen := recAuth[lk]; !seen {
			recAuth[lk] = m.Spec.HTTPReq.Header[hk]
		}
	}
	liveAuth := make(map[string][]string)
	for hk, vs := range input.header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		liveAuth[lk] = append(liveAuth[lk], vs...)
	}
	checked := make(map[string]struct{}, len(recAuth)+len(liveAuth))
	for lk := range recAuth {
		checked[lk] = struct{}{}
	}
	for lk := range liveAuth {
		checked[lk] = struct{}{}
	}
	for lk := range checked {
		rv, inRec := recAuth[lk]
		lvs, inLive := liveAuth[lk]
		if n.header[lk] {
			continue
		}
		if inRec != inLive {
			return true
		}
		if !sameHeaderValue(lk, rv, lvs) {
			return true
		}
	}
	return false
}

func strictNoiseDetectValueMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet) (map[string][]string, map[string][]changedScalarPair, bool) {
	r := m.Spec.HTTPReq
	if r == nil {
		return nil, nil, false
	}
	if hasBlockedAuthOrIdentityHeaderDiff(input, m, n) {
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
	changedVals := make(map[string][]changedScalarPair, len(detected))
	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
		if !verifyJSONValueOnly(recBody, input.body, known, detected, k, valIsNoise, baseOpts, inboundIdx, changedVals) {
			return nil, nil, false
		}
	case isFormURLEncoded(r.Header):
		if !verifyFormValueOnly(string(recBody), string(input.body), known, detected, k, valIsNoise, baseOpts, inboundIdx, changedVals) {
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
	if path == "" {
		return false
	}
	for _, seg := range strings.Split(path, ".") {
		if idx := strings.IndexByte(seg, '['); idx >= 0 {
			seg = seg[:idx]
		}
		seg = strings.ToLower(strings.TrimSpace(seg))
		if seg == "" {
			continue
		}
		if mismatch.IsSensitiveKey(seg) {
			return true
		}
		seg = strings.ReplaceAll(seg, "-", "_")
		switch seg {
		case "user", "userid", "user_id", "username", "user_name",
			"account", "accountid", "account_id", "account_ref",
			"customer", "customerid", "customer_id",
			"tenant", "tenantid", "tenant_id",
			"org", "orgid", "org_id", "organization", "organization_id",
			"owner", "owner_id", "email", "e_mail",
			"phone", "phone_number", "phonenumber", "ssn",
			"role", "roles", "scope", "scopes", "permission", "permissions",
			"principal", "subject", "sub", "actor", "caller", "identity", "login",
			"member", "member_id", "assertion",
			"client", "clientid", "client_id",
			"auth", "credential", "credentials", "session",
			"token", "secret", "password", "passwd", "apikey", "api_key",
			"sig", "signature", "hmac", "x_amz_signature", "x_amz_credential", "x_amz_security_token":
			return true
		}
	}
	return false
}

func looksLikeJWTString(s string) bool {
	if len(s) < 20 || !strings.HasPrefix(s, "eyJ") {
		return false
	}
	return strings.Count(s, ".") == 2
}

func isBlockedLearnScalar(exactPath, rv, lv string, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet) bool {
	if looksLikeJWTString(rv) || looksLikeJWTString(lv) {
		return true
	}
	if mismatch.LooksLikeSecretValue(rv) || mismatch.LooksLikeSecretValue(lv) {
		return true
	}
	if baseOpts.IsKnownValue != nil && (baseOpts.IsKnownValue(rv) || baseOpts.IsKnownValue(lv)) {
		return true
	}
	if baseOpts.IsInboundFieldValue != nil && (baseOpts.IsInboundFieldValue(exactPath, rv) || baseOpts.IsInboundFieldValue(exactPath, lv)) {
		return true
	}
	if inboundIdx != nil && (inboundIdx.HasAnyInboundFieldValue(rv) || inboundIdx.HasAnyInboundFieldValue(lv)) {
		return true
	}
	return false
}

func verifyJSONValueOnly(recBody, liveBody []byte, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, changedVals map[string][]changedScalarPair) bool {
	recVal, ok := decodeJSONDoc(recBody)
	if !ok {
		return false
	}
	liveVal, ok := decodeJSONDoc(liveBody)
	if !ok {
		return false
	}
	return walkJSONValueOnly("", "", recVal, liveVal, known, detected, k, valIsNoise, baseOpts, inboundIdx, 0, changedVals)
}

func walkJSONValueOnly(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, depth int, changedVals map[string][]changedScalarPair) bool {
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
			if !walkJSONValueOnly(childExact, childLegacy, rChild, lChild, known, detected, k, valIsNoise, baseOpts, inboundIdx, depth+1, changedVals) {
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
			if !walkJSONValueOnly(elemExact, elemLegacy, rv[i], lv[i], known, detected, k, valIsNoise, baseOpts, inboundIdx, depth+1, changedVals) {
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
		if isBlockedLearnScalar(exactPath, rv, lv, baseOpts, inboundIdx) {
			return false
		}
		changedVals[exactPath] = append(changedVals[exactPath], changedScalarPair{rec: rv, live: lv})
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
		if isBlockedLearnScalar(exactPath, rv.String(), lv.String(), baseOpts, inboundIdx) {
			return false
		}
		changedVals[exactPath] = append(changedVals[exactPath], changedScalarPair{rec: rv, live: lv})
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

func isFormBoolLiteral(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "false":
		return true
	}
	return false
}

func verifyFormValueOnly(recRaw, liveRaw string, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, changedVals map[string][]changedScalarPair) bool {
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
			if isFormBoolLiteral(rVals[i]) || isFormBoolLiteral(lVals[i]) {
				return false
			}
			if !isPathDetected(key, detected) || isNoiseLearnBlockedKey(key) {
				return false
			}
			if isBlockedLearnScalar(key, rVals[i], lVals[i], baseOpts, inboundIdx) {
				return false
			}
			changedVals[key] = append(changedVals[key], changedScalarPair{rec: rVals[i], live: lVals[i]})
		}
	}
	return len(changedVals) > 0
}

// collectSameRouteRecordedHTTPMocks enumerates all recorded HTTP mocks on the
// same method+path. Calls RangeRecordedSet(models.HTTP) FIRST so non-HTTP
// protocols are never loaded from disk, falling back to RangeAllRecordedSet
// only when the store has no per-kind index. Fails closed (complete=false) on
// incomplete scans, load errors, or context cancellation.
func collectSameRouteRecordedHTTPMocks(ctx context.Context, input *req, pool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise) (out []*models.Mock, complete bool, err error) {
	if input == nil || input.url == nil {
		return nil, false, nil
	}
	maskedLivePath := maskedExactPath(input.url.Path, n.url)
	seen := make(map[string]struct{}, len(pool))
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
	if mockDb == nil {
		return nil, false, nil
	}
	loadFailed := false
	visit := func(name string, load func() (*models.Mock, error)) bool {
		if ctx.Err() != nil {
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
		}
		m, lerr := load()
		if lerr != nil {
			loadFailed = true
			return false
		}
		if m != nil {
			add(m)
		}
		return true
	}
	whole, rerr := integrations.RangeRecordedSet(mockDb, models.HTTP, visit)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if rerr != nil || loadFailed {
		return nil, false, rerr
	}
	if whole {
		return out, true, nil
	}
	whole, rerr = integrations.RangeAllRecordedSet(mockDb, visit)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if rerr != nil || loadFailed || !whole {
		return nil, false, rerr
	}
	return out, true, nil
}

type routeFieldOwner struct {
	onlyMock string
	multiple bool
}

type sameRouteFieldIndex struct {
	// path -> normalized scalar key -> owner(s) across same-route recordings.
	values map[string]map[string]routeFieldOwner
}

func normRouteScalarKey(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return "s:" + x, true
	case json.Number:
		s := strings.TrimSpace(x.String())
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return "n:" + strconv.FormatFloat(f, 'g', -1, 64), true
		}
		return "n:" + s, true
	default:
		return "", false
	}
}

func (idx *sameRouteFieldIndex) record(path, valKey, mockName string) {
	if idx.values == nil {
		idx.values = make(map[string]map[string]routeFieldOwner)
	}
	byVal := idx.values[path]
	if byVal == nil {
		byVal = make(map[string]routeFieldOwner)
		idx.values[path] = byVal
	}
	cur, exists := byVal[valKey]
	if !exists {
		byVal[valKey] = routeFieldOwner{onlyMock: mockName}
		return
	}
	if !cur.multiple && (cur.onlyMock == "" || mockName == "" || cur.onlyMock != mockName) {
		cur.multiple = true
		byVal[valKey] = cur
	}
}

func indexJSONLeaves(exactPath string, v any, mockName string, depth int, idx *sameRouteFieldIndex) {
	if depth > maxNoiseDetectDepth {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			childPath := k
			if exactPath != "" {
				childPath = exactPath + "." + k
			}
			indexJSONLeaves(childPath, child, mockName, depth+1, idx)
		}
	case []any:
		for i, child := range x {
			indexJSONLeaves(exactPath+"["+strconv.Itoa(i)+"]", child, mockName, depth+1, idx)
		}
	case string, json.Number:
		if key, ok := normRouteScalarKey(x); ok {
			idx.record(collapseClockArrayIndices(exactPath), key, mockName)
		}
	}
}

func buildSameRouteFieldIndex(ctx context.Context, routeMocks []*models.Mock) (*sameRouteFieldIndex, bool, error) {
	idx := &sameRouteFieldIndex{}
	for _, m := range routeMocks {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		body := recordedBody(m.Spec.HTTPReq)
		if len(body) == 0 {
			continue
		}
		if len(body) > maxNoiseDetectBodyBytes {
			return nil, false, nil
		}
		if pkg.IsJSON(body) {
			doc, ok := decodeJSONDoc(body)
			if !ok {
				return nil, false, nil
			}
			indexJSONLeaves("", doc, m.Name, 0, idx)
		} else if isFormURLEncoded(m.Spec.HTTPReq.Header) {
			q, err := url.ParseQuery(string(body))
			if err != nil {
				return nil, false, nil
			}
			for k, vs := range q {
				for _, rv := range vs {
					if key, ok := normRouteScalarKey(rv); ok {
						idx.record(k, key, m.Name)
					}
				}
			}
		}
	}
	return idx, true, nil
}

func (idx *sameRouteFieldIndex) hasKnownOtherValue(self *models.Mock, changedVals map[string][]changedScalarPair) bool {
	if idx == nil || len(idx.values) == 0 || len(changedVals) == 0 {
		return false
	}
	selfName := ""
	if self != nil {
		selfName = self.Name
	}
	for path, pairs := range changedVals {
		byVal := idx.values[collapseClockArrayIndices(path)]
		if len(byVal) == 0 {
			continue
		}
		for _, pair := range pairs {
			valKey, ok := normRouteScalarKey(pair.live)
			if !ok {
				continue
			}
			owner, found := byVal[valKey]
			if !found {
				continue
			}
			if owner.multiple || owner.onlyMock == "" || selfName == "" || owner.onlyMock != selfName {
				return true
			}
		}
	}
	return false
}

// isLearnProseFreeText reports whether s is multi-word free-text prose (at
// least two whitespace-separated words), distinguishing free-text notes from
// single-token identifiers such as "ord-12345" or opaque codes.
func isLearnProseFreeText(s string) bool {
	return len(strings.Fields(s)) >= 2
}

// hasDifferentLoginOrIdentityHeaderForServed reports whether live input
// represents a DIFFERENT logged-in user or changed explicit non-Authorization
// identity header compared to recorded mock m. Same-user SigV4 signature
// rotation, rotated same-user JWTs, and Idempotency-Key changes return false.
func hasDifferentLoginOrIdentityHeaderForServed(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if cls, _, _, _ := classifyLoginDetail(input, m, n); cls == loginOtherKnown {
		return true
	}
	isStrictIdentityHeader := func(lk string) bool {
		switch lk {
		case "proxy-authorization", "cookie", "x-api-key", "api-key", "x-auth-token",
			"x-forwarded-user", "x-remote-user", "x-auth-user",
			"x-user-id", "x-tenant-id", "x-account-id", "x-org-id", "x-client-id":
			return true
		}
		return false
	}
	recKeys := make([]string, 0, len(m.Spec.HTTPReq.Header))
	for hk := range m.Spec.HTTPReq.Header {
		recKeys = append(recKeys, hk)
	}
	sort.Strings(recKeys)
	recAuth := make(map[string]string)
	for _, hk := range recKeys {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isStrictIdentityHeader(lk) {
			continue
		}
		if _, seen := recAuth[lk]; !seen {
			recAuth[lk] = m.Spec.HTTPReq.Header[hk]
		}
	}
	liveAuth := make(map[string][]string)
	for hk, vs := range input.header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isStrictIdentityHeader(lk) {
			continue
		}
		liveAuth[lk] = append(liveAuth[lk], vs...)
	}
	checked := make(map[string]struct{}, len(recAuth)+len(liveAuth))
	for lk := range recAuth {
		checked[lk] = struct{}{}
	}
	for lk := range liveAuth {
		checked[lk] = struct{}{}
	}
	for lk := range checked {
		rv, inRec := recAuth[lk]
		lvs, inLive := liveAuth[lk]
		if n.header[lk] {
			continue
		}
		if inRec != inLive {
			return true
		}
		if !sameHeaderValue(lk, rv, lvs) {
			return true
		}
	}
	return false
}

// isNumberedBusinessID reports whether recStr and liveStr look like a pinned
// business reference ID of the form "<letters>[-_]<digits>" (e.g. "ord-12345"
// -> "ord-67890"), excluding host/pod/node/instance fields.
func isNumberedBusinessID(path, recStr, liveStr string) bool {
	leaf := path
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	if br := strings.IndexByte(leaf, '['); br >= 0 {
		leaf = leaf[:br]
	}
	switch strings.ToLower(leaf) {
	case "host", "hostname", "pod", "pod_name", "podname", "node", "node_name", "nodename", "instance", "instance_id":
		return false
	}
	isNumID := func(s string) bool {
		if len(s) < 5 || len(s) > 32 {
			return false
		}
		sep := strings.IndexAny(s, "-_")
		if sep < 2 || sep > 10 || sep+3 > len(s) {
			return false
		}
		for i := 0; i < sep; i++ {
			c := s[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return false
			}
		}
		for i := sep + 1; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return true
	}
	return isNumID(recStr) && isNumID(liveStr)
}

// strictNoiseDetectServedDynamicBody extracts safe ReqBodyNoise marks for a
// recording that strictDynamicValServeMode has already decided to serve under
// --mock-noise-detection. It covers app-made fields (UUID/timestamp), measured
// fields (duration_ms), nested JSON-in-string payloads (marking the outer
// string field such as body.Entries[].Detail or body.Message), and served
// unclear fields (otp, hostname, pid, dates, nanoid, free-text prose), while
// keeping user regex patterns, clock-barred paths, identity/WHO keys, secrets,
// different-user logins, structural/boolean diffs, and numbered business IDs
// (ord-12345) strictly closed.
func strictNoiseDetectServedDynamicBody(
	ctx context.Context,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	cand dynamicMatchCandidate,
) map[string][]string {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(input.body) == 0 || len(input.body) > maxNoiseDetectBodyBytes {
		return nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil
	}
	if cand.hasClockMismatch || hasDifferentLoginOrIdentityHeaderForServed(input, m, n) {
		return nil
	}
	r := m.Spec.HTTPReq
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return nil
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return nil
	}
	recBody := recordedBody(r)
	if len(recBody) == 0 || len(recBody) > maxNoiseDetectBodyBytes {
		return nil
	}
	detected, comparable := n.noiseEngine.Detect(m, input.body, n.userBodyNoiseRaw)
	if !comparable || len(detected) == 0 {
		return nil
	}
	clockLegacy := make(map[string]struct{}, len(k.clocks)*2)
	for cp := range k.clocks {
		clockLegacy[cp] = struct{}{}
		clockLegacy[collapseClockArrayIndices(cp)] = struct{}{}
	}
	for kPath := range mocknoise.StripBodyPrefix(detected) {
		if pats, ok := n.body.Patterns(kPath); ok && len(pats) > 0 {
			return nil
		}
		if k.noiseBarred("body." + kPath) {
			return nil
		}
		if _, isClock := clockLegacy["body."+kPath]; isClock {
			delete(detected, "body."+kPath)
			delete(detected, kPath)
			continue
		}
		if isNoiseLearnBlockedKey(kPath) {
			return nil
		}
	}
	if len(detected) == 0 {
		return nil
	}

	known := n.noiseEngine.KnownNoise(m, n.userBodyNoiseRaw)
	var valIsNoise func(string) bool
	if nc := util.NewNoiseChecker(m.Noise); nc != nil {
		valIsNoise = nc.IsNoisy
	}

	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
		recVal, okR := decodeJSONDoc(recBody)
		liveVal, okL := decodeJSONDoc(input.body)
		if !okR || !okL {
			return nil
		}
		matchedAny := false
		if !walkJSONServedDynamic("", "", recVal, liveVal, known, detected, k, valIsNoise, 0, &matchedAny) || !matchedAny {
			return nil
		}
	case isFormURLEncoded(r.Header):
		if !verifyFormServedDynamic(string(recBody), string(input.body), known, detected, k, valIsNoise) {
			return nil
		}
	default:
		return nil
	}

	mMerged := *m
	mMerged.Spec.ReqBodyNoise = mergeReqBodyNoise(m.Spec.ReqBodyNoise, detected)
	nVerify := n
	nVerify.unmaskMarks = false
	kMerged := newStrictKnown(&mMerged, nVerify, nil)
	kMerged.envCtx = ctx
	if len(kMerged.bodyDiffs(r, input)) > 0 {
		return nil
	}
	return detected
}

func isServedDynamicScalarSafe(path, recStr, liveStr string, nestedDepth int) bool {
	if isNoiseLearnBlockedKey(path) {
		return false
	}
	if (mismatch.LooksLikeSecretValue(recStr) && !looksLikeJWTString(recStr)) ||
		(mismatch.LooksLikeSecretValue(liveStr) && !looksLikeJWTString(liveStr)) {
		return false
	}
	if isNumberedBusinessID(path, recStr, liveStr) {
		return false
	}
	if nestedDepth < 8 && pkg.IsJSON([]byte(recStr)) && pkg.IsJSON([]byte(liveStr)) {
		recDoc, okR := decodeJSONDoc([]byte(recStr))
		liveDoc, okL := decodeJSONDoc([]byte(liveStr))
		if okR && okL {
			return walkNestedJSONServedDynamic("", recDoc, liveDoc, nestedDepth+1)
		}
	}
	return true
}

func walkNestedJSONServedDynamic(path string, rec, live any, nestedDepth int) bool {
	if nestedDepth > 16 {
		return false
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
			next := key
			if path != "" {
				next = path + "." + key
			}
			if !walkNestedJSONServedDynamic(next, rChild, lChild, nestedDepth+1) {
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
			if !walkNestedJSONServedDynamic(path, rv[i], lv[i], nestedDepth+1) {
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
		return isServedDynamicScalarSafe(path, rv, lv, nestedDepth)
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() {
			return true
		}
		return isServedDynamicScalarSafe(path, rv.String(), lv.String(), nestedDepth)
	case bool:
		lv, ok := live.(bool)
		return ok && rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func walkJSONServedDynamic(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, depth int, matchedAny *bool) bool {
	if depth > 64 {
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
			nextExact := key
			nextLegacy := key
			if exactPath != "" {
				nextExact = exactPath + "." + key
				nextLegacy = legacyPath + "." + key
			}
			if !walkJSONServedDynamic(nextExact, nextLegacy, rChild, lChild, known, detected, k, valIsNoise, depth+1, matchedAny) {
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
			nextExact := exactPath + "[" + strconv.Itoa(i) + "]"
			nextLegacy := legacyPath + "[]"
			if !walkJSONServedDynamic(nextExact, nextLegacy, rv[i], lv[i], known, detected, k, valIsNoise, depth+1, matchedAny) {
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
		if valIsNoise != nil && (valIsNoise(rv) || valIsNoise(lv)) {
			return true
		}
		if !isPathDetected(exactPath, detected) && !isPathDetected(legacyPath, detected) {
			return false
		}
		if !isServedDynamicScalarSafe(legacyPath, rv, lv, 0) {
			return false
		}
		*matchedAny = true
		return true
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() {
			return true
		}
		if valIsNoise != nil && (valIsNoise(rv.String()) || valIsNoise(lv.String())) {
			return true
		}
		if !isPathDetected(exactPath, detected) && !isPathDetected(legacyPath, detected) {
			return false
		}
		if !isServedDynamicScalarSafe(legacyPath, rv.String(), lv.String(), 0) {
			return false
		}
		*matchedAny = true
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

func verifyFormServedDynamic(recStr, liveStr string, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool) bool {
	recVals, errR := url.ParseQuery(recStr)
	liveVals, errL := url.ParseQuery(liveStr)
	if errR != nil || errL != nil || len(recVals) != len(liveVals) {
		return false
	}
	matchedAny := false
	for key, rvs := range recVals {
		lvs, exists := liveVals[key]
		if !exists || len(rvs) != len(lvs) {
			return false
		}
		if isPathKnownNoise(key, key, strings.Join(rvs, ","), strings.Join(lvs, ","), known, k) {
			continue
		}
		for i := range rvs {
			if rvs[i] == lvs[i] {
				continue
			}
			if valIsNoise != nil && (valIsNoise(rvs[i]) || valIsNoise(lvs[i])) {
				continue
			}
			if isFormBoolLiteral(rvs[i]) || isFormBoolLiteral(lvs[i]) {
				return false
			}
			if !isPathDetected(key, detected) {
				return false
			}
			if !isServedDynamicScalarSafe(key, rvs[i], lvs[i], 0) {
				return false
			}
			matchedAny = true
		}
	}
	return matchedAny
}

// learnedNoiseForDynamicUnclearPick learns non-WHO body multi-word prose
// fields when --mock-noise-detection is ON and strictDynamicValServeMode
// serves an owned, unambiguous (or all-owned same-field) unclear body-value
// match, so automatic replay persists noise.req marks in mocks.yaml without
// ever learning numbered IDs or contaminating multi-field bodies.
func learnedNoiseForDynamicUnclearPick(
	ctx context.Context,
	picked *models.Mock,
	input *req,
	live destination,
	pool []*models.Mock,
	chosen []dynamicMatchCandidate,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	baseOpts dynamicval.Options,
	cand dynamicMatchCandidate,
) map[string][]string {
	if picked == nil || picked.Spec.HTTPReq == nil || input == nil || len(input.body) == 0 {
		return nil
	}
	if own == nil || !own(picked) || picked.TestModeInfo.Concurrent ||
		isOutsideOpenTestForNoiseLearn(ctx, mockDb) || integrations.InBackground(mockDb, picked.Name) {
		return nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil
	}
	if baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0 ||
		cand.hasClockMismatch ||
		cand.unclearInURL || cand.unclearInPath ||
		len(cand.fields) == 0 {
		return nil
	}
	// Require unambiguous or all-owned same-field cardinality across chosen.
	if len(chosen) > 1 {
		refFields := make(map[string]struct{}, len(cand.fields))
		for _, f := range cand.fields {
			refFields[f] = struct{}{}
		}
		for _, c := range chosen {
			if c.mock == nil || !own(c.mock) || c.mock.TestModeInfo.Concurrent || len(c.fields) != len(refFields) {
				return nil
			}
			for _, f := range c.fields {
				if _, ok := refFields[f]; !ok {
					return nil
				}
			}
		}
	}
	for _, f := range cand.fields {
		if !strings.HasPrefix(f, "body.") {
			return nil
		}
	}
	_, _, inboundIdx := httpDynamicValOptions(mockDb)
	detected, changedVals, ok := strictNoiseDetectValueMatchesMock(ctx, input, live, picked, n, baseOpts, inboundIdx)
	if !ok || len(detected) == 0 || len(changedVals) == 0 {
		return nil
	}
	// Every differing scalar in the body must be either multi-word free-text
	// prose on BOTH sides or an app-made/measured value (UUID/timestamp/duration);
	// numbered IDs (e.g. "ord-12345") or mixed prose+ID bodies fail closed here.
	opts := baseOpts
	opts.RecordedAt = recordedTimestampOf(picked)
	for path, pairs := range changedVals {
		if len(pairs) == 0 {
			return nil
		}
		for _, pair := range pairs {
			rs, rOK := pair.rec.(string)
			ls, lOK := pair.live.(string)
			if rOK && lOK && isLearnProseFreeText(rs) && isLearnProseFreeText(ls) {
				continue
			}
			if isNoiseDetectDynamicScalar(path, scalarText(pair.rec), scalarText(pair.live), opts) {
				continue
			}
			return nil
		}
	}
	sameRoute, complete, err := collectSameRouteRecordedHTTPMocks(ctx, input, pool, mockDb, n)
	if err != nil || !complete {
		return nil
	}
	routeIdx, idxComplete, err := buildSameRouteFieldIndex(ctx, sameRoute)
	if err != nil || !idxComplete || routeIdx.hasKnownOtherValue(picked, changedVals) {
		return nil
	}
	return detected
}
