package http

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const maxWordSkeletonBodyBytes = 64 << 10 // 64 KiB cap (matches clock-distance JSON body scan)

var (
	// Mask RFC3339/ISO timestamps, dates, times, UUIDs, long hex/mixed codes
	// containing digits, and plain numbers so fixed prose words remain intact.
	wordMaskTimestampRE = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	wordMaskUUIDRE      = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	wordMaskDateRE      = regexp.MustCompile(`\b(?:\d{4}[-/]\d{2}[-/]\d{2}|\d{2}[-/]\d{2}[-/]\d{4})\b`)
	wordMaskTimeRE      = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
	wordMaskHexCodeRE   = regexp.MustCompile(`(?i)\b[0-9a-f]{8,}\b`)
)

// maskTextNumbersCodesTimes extracts the sequence of real fixed words from s
// (ASCII letters only, length >= 4, not all hex) while masking timestamps,
// UUIDs, dates, times, numbers, short tokens, hex codes, and mixed-digit IDs.
// This ensures fixed prose words ("heartbeat ... trace" vs "order ... placed
// ... trace") stay distinct while random codes in bulktext200 never count as
// differing words.
func maskTextNumbersCodesTimes(s string) string {
	if s == "" {
		return ""
	}
	masked := wordMaskTimestampRE.ReplaceAllString(s, " ")
	masked = wordMaskUUIDRE.ReplaceAllString(masked, " ")
	masked = wordMaskDateRE.ReplaceAllString(masked, " ")
	masked = wordMaskTimeRE.ReplaceAllString(masked, " ")
	masked = wordMaskHexCodeRE.ReplaceAllString(masked, " ")
	var words []string
	i := 0
	for i < len(masked) {
		if isWordTokenChar(rune(masked[i])) {
			start := i
			allLetters := true
			allHex := true
			for i < len(masked) && isWordTokenChar(rune(masked[i])) {
				c := masked[i]
				isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
				if !isLetter {
					allLetters = false
				}
				isHex := (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
				if !isHex {
					allHex = false
				}
				i++
			}
			tok := masked[start:i]
			if allLetters && len(tok) >= 4 && !allHex {
				words = append(words, strings.ToLower(tok))
			}
			continue
		}
		i++
	}
	return strings.Join(words, " ")
}

func isWordTokenChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-'
}

func hasRealWordSkeleton(s string) bool {
	return s != ""
}

// bodyWordSkeletonDiffs compares real-word skeletons of matching string
// fields between liveBody and recBody (including fields marked as noise).
// Counts a field as compared/different ONLY when BOTH texts contain at least
// one real word (letters only, length >= 4, not all hex), so random codes in
// bulktext200 never count as word differences.
func bodyWordSkeletonDiffs(liveBody, recBody []byte) (int, int) {
	if len(liveBody) == 0 || len(recBody) == 0 || len(liveBody) > maxWordSkeletonBodyBytes || len(recBody) > maxWordSkeletonBodyBytes {
		return 0, 0
	}
	if pkg.IsJSON(liveBody) && pkg.IsJSON(recBody) {
		liveVal, okL := decodeJSONForWordSkeleton(liveBody)
		recVal, okR := decodeJSONForWordSkeleton(recBody)
		if !okL || !okR {
			return 0, 0
		}
		var diffs, compared int
		compareJSONWordSkeleton(liveVal, recVal, 0, &diffs, &compared)
		return diffs, compared
	}
	if strings.Contains(string(liveBody), "=") && strings.Contains(string(recBody), "=") {
		if lq, errL := url.ParseQuery(string(liveBody)); errL == nil && len(lq) > 0 {
			if rq, errR := url.ParseQuery(string(recBody)); errR == nil && len(rq) > 0 {
				var diffs, compared int
				for k, lvs := range lq {
					rvs, ok := rq[k]
					if !ok || len(lvs) != len(rvs) {
						continue
					}
					for i := range lvs {
						lm := maskTextNumbersCodesTimes(lvs[i])
						rm := maskTextNumbersCodesTimes(rvs[i])
						if !hasRealWordSkeleton(lm) || !hasRealWordSkeleton(rm) {
							continue
						}
						compared++
						if lm != rm {
							diffs++
						}
					}
				}
				return diffs, compared
			}
		}
	}
	lm := maskTextNumbersCodesTimes(string(liveBody))
	rm := maskTextNumbersCodesTimes(string(recBody))
	if !hasRealWordSkeleton(lm) || !hasRealWordSkeleton(rm) {
		return 0, 0
	}
	if lm != rm {
		return 1, 1
	}
	return 0, 1
}

func decodeJSONForWordSkeleton(raw []byte) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

func compareJSONWordSkeleton(live, rec any, depth int, diffs, compared *int) {
	if depth > 32 {
		return
	}
	switch lv := live.(type) {
	case map[string]any:
		rv, ok := rec.(map[string]any)
		if !ok {
			return
		}
		for k, lChild := range lv {
			rChild, exists := rv[k]
			if !exists {
				continue
			}
			compareJSONWordSkeleton(lChild, rChild, depth+1, diffs, compared)
		}
	case []any:
		rv, ok := rec.([]any)
		if !ok {
			return
		}
		n := len(lv)
		if len(rv) < n {
			n = len(rv)
		}
		for i := 0; i < n; i++ {
			compareJSONWordSkeleton(lv[i], rv[i], depth+1, diffs, compared)
		}
	case string:
		rv, ok := rec.(string)
		if !ok {
			return
		}
		lm := maskTextNumbersCodesTimes(lv)
		rm := maskTextNumbersCodesTimes(rv)
		if !hasRealWordSkeleton(lm) || !hasRealWordSkeleton(rm) {
			return
		}
		*compared++
		if lm != rm {
			*diffs++
		}
	}
}

// wordLoginTier maps a candidate's login classification into an ordered 3-tier
// rank (loginSameKnown=2 > loginUnknown=1 > loginOtherKnown=0).
func wordLoginTier(input *req, m *models.Mock, n strictNoise) int {
	cls, _, _ := classifyLoginForMock(input, m, n)
	switch cls {
	case loginSameKnown:
		return 2
	case loginOtherKnown:
		return 0
	default:
		return 1
	}
}

// narrowFitsByWordSkeleton narrows ONLY the leading (sameHost, loginTier) tier
// of already host/login-ranked fits to the fewest real-word differences when
// candidates in that leading tier actually differ in fixed words. Lower
// host/login tiers remain untouched behind the narrowed leading tier so host
// and login policy never lose to word skeleton.
func narrowFitsByWordSkeleton(input *req, live destination, n strictNoise, fits []*models.Mock) []*models.Mock {
	if input == nil || len(fits) <= 1 || len(input.body) == 0 || len(input.body) > maxWordSkeletonBodyBytes {
		return fits
	}
	if fits[0] == nil || fits[0].Spec.HTTPReq == nil {
		return fits
	}
	topHost := sameDestination(live, recordedDestination(fits[0]))
	topLogin := wordLoginTier(input, fits[0], n)
	tierEnd := 1
	for tierEnd < len(fits) {
		m := fits[tierEnd]
		if m == nil || m.Spec.HTTPReq == nil {
			break
		}
		if sameDestination(live, recordedDestination(m)) != topHost || wordLoginTier(input, m, n) != topLogin {
			break
		}
		tierEnd++
	}
	if tierEnd <= 1 {
		return fits
	}
	minDiffs := -1
	maxDiffs := -1
	diffsByIdx := make([]int, tierEnd)
	anyCompared := false
	for i := 0; i < tierEnd; i++ {
		m := fits[i]
		d, cmp := bodyWordSkeletonDiffs(input.body, recordedBody(m.Spec.HTTPReq))
		if cmp > 0 {
			anyCompared = true
		}
		diffsByIdx[i] = d
		if minDiffs < 0 || d < minDiffs {
			minDiffs = d
		}
		if d > maxDiffs {
			maxDiffs = d
		}
	}
	if !anyCompared || minDiffs == maxDiffs {
		return fits
	}
	out := make([]*models.Mock, 0, len(fits))
	for i := 0; i < tierEnd; i++ {
		if diffsByIdx[i] == minDiffs {
			out = append(out, fits[i])
		}
	}
	if len(out) == 0 {
		return fits
	}
	out = append(out, fits[tierEnd:]...)
	return out
}

// narrowDynamicCandsByWordSkeleton drops a candidate whose real fixed-word
// skeleton differs from liveBody ONLY when another candidate in the pool has
// strictly fewer real-word differences AND is at least as good on host, login
// tier (sameKnown > unknown > otherKnown), clock match, and binding hits.
// Ranking only: host, login, clock distance, and bindings never lose to word
// skeleton.
func narrowDynamicCandsByWordSkeleton(input *req, live destination, n strictNoise, appCands, unclearCands []dynamicMatchCandidate) ([]dynamicMatchCandidate, []dynamicMatchCandidate) {
	if input == nil || len(appCands)+len(unclearCands) <= 1 || len(input.body) == 0 || len(input.body) > maxWordSkeletonBodyBytes {
		return appCands, unclearCands
	}
	type candMeta struct {
		diffs     int
		compared  int
		sameHost  bool
		loginTier int
		clockOK   bool
		boundHits int
	}
	evalMeta := func(c dynamicMatchCandidate) candMeta {
		if c.mock == nil || c.mock.Spec.HTTPReq == nil {
			return candMeta{diffs: 1 << 20}
		}
		d, cmp := bodyWordSkeletonDiffs(input.body, recordedBody(c.mock.Spec.HTTPReq))
		return candMeta{
			diffs:     d,
			compared:  cmp,
			sameHost:  sameDestination(live, recordedDestination(c.mock)),
			loginTier: wordLoginTier(input, c.mock, n),
			clockOK:   !c.hasClockMismatch,
			boundHits: c.boundHits,
		}
	}
	all := make([]candMeta, 0, len(appCands)+len(unclearCands))
	for _, c := range appCands {
		all = append(all, evalMeta(c))
	}
	for _, c := range unclearCands {
		all = append(all, evalMeta(c))
	}
	dominated := func(cm candMeta) bool {
		if cm.compared == 0 || cm.diffs == 0 {
			return false
		}
		for _, om := range all {
			if om.compared == 0 || om.diffs >= cm.diffs {
				continue
			}
			if cm.sameHost && !om.sameHost {
				continue
			}
			if om.loginTier < cm.loginTier {
				continue
			}
			if cm.clockOK && !om.clockOK {
				continue
			}
			if om.boundHits < cm.boundHits {
				continue
			}
			return true
		}
		return false
	}
	outApp := make([]dynamicMatchCandidate, 0, len(appCands))
	for i, c := range appCands {
		if !dominated(all[i]) {
			outApp = append(outApp, c)
		}
	}
	outUnc := make([]dynamicMatchCandidate, 0, len(unclearCands))
	for i, c := range unclearCands {
		if !dominated(all[len(appCands)+i]) {
			outUnc = append(outUnc, c)
		}
	}
	if len(outApp)+len(outUnc) == 0 {
		return appCands, unclearCands
	}
	return outApp, outUnc
}

func (tr *servedInReplayTracker) recordWordClaim(m *models.Mock, liveBody []byte) {
	if tr == nil || m == nil || m.Name == "" || m.Spec.HTTPReq == nil || len(liveBody) == 0 {
		return
	}
	recBody := recordedBody(m.Spec.HTTPReq)
	diffs, compared := bodyWordSkeletonDiffs(liveBody, recBody)
	if compared == 0 || diffs == 0 {
		return
	}
	tr.mu.Lock()
	if tr.takenByOtherWords == nil {
		tr.takenByOtherWords = make(map[string]*models.Mock, 8)
	}
	if _, exists := tr.takenByOtherWords[m.Name]; !exists {
		tr.takenByOtherWords[m.Name] = m
	}
	tr.mu.Unlock()
}

func (tr *servedInReplayTracker) snapshotWordStolenCandidates() []*models.Mock {
	if tr == nil {
		return nil
	}
	tr.mu.RLock()
	if len(tr.takenByOtherWords) == 0 {
		tr.mu.RUnlock()
		return nil
	}
	out := make([]*models.Mock, 0, len(tr.takenByOtherWords))
	for name, m := range tr.takenByOtherWords {
		if m == nil || tr.reclaimedOnce[name] {
			continue
		}
		out = append(out, m)
	}
	tr.mu.RUnlock()
	return out
}

func (tr *servedInReplayTracker) claimReclaimOnce(name string) bool {
	if tr == nil || name == "" {
		return false
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.reclaimedOnce[name] {
		return false
	}
	if tr.reclaimedOnce == nil {
		tr.reclaimedOnce = make(map[string]bool, 8)
	}
	tr.reclaimedOnce[name] = true
	return true
}

// strictReclaimWordStolenMock is a narrow safety net when a call misses after
// its matching recording was already taken by another call with different
// fixed words. A consumed recording may be served once more ONLY when all
// four conditions hold:
//   - (a) the prior call that took it had different fixed words;
//   - (b) this call's fixed words equal the recording's (and all non-noise,
//     head, and clock checks hold -- never for another fixed date);
//   - (c) the recording belongs to the open test (never another test or pool
//     mock), with matching login/WHO headers and destination;
//   - (d) at most once per recording, with one Info notice per set.
func (h *HTTP) strictReclaimWordStolenMock(
	ctx context.Context,
	input *req,
	live destination,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
) *models.Mock {
	if input == nil || len(input.body) == 0 || mockDb == nil || own == nil || n.noiseStrict {
		return nil
	}
	if gen, hasGen := integrations.StagingGenerationOf(mockDb, models.HTTP); hasGen && gen == integrations.RestagedGeneration {
		return nil
	}
	st := servedInReplayFor(mockDb)
	if st == nil {
		return nil
	}
	cands := st.snapshotWordStolenCandidates()
	if len(cands) == 0 {
		return nil
	}
	unmaskedN := unmaskedStrictNoise(n)
	var matching []*models.Mock
	baseOpts, _, _ := httpDynamicValOptions(mockDb)
	for _, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil || hasVariables(m) || models.IsMessageDelivery(m) {
			continue
		}
		if !own(m) {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		if !outsideWriteWHOHeadersEqual(input, m, unmaskedN) {
			continue
		}
		if cls, _, _ := classifyLoginForMock(input, m, unmaskedN); cls == loginOtherKnown {
			continue
		}
		if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
			continue
		}
		k := newStrictKnown(m, n, nil)
		k.envCtx = ctx
		if len(k.clockDiffs(ctx, input, m)) > 0 {
			continue
		}
		unmaskedDiffs := strictDiff(ctx, input, live, m, unmaskedN)
		if len(unmaskedDiffs) > 0 {
			opts := baseOpts
			opts.RecordedAt = recordedTimestampOf(m)
			livePath := ""
			liveRawQuery := ""
			var liveQuery url.Values
			if input.url != nil {
				livePath = input.url.Path
				liveRawQuery = input.url.RawQuery
				liveQuery = input.url.Query()
			}
			// Any clock mismatch (including fixed-date mismatches like fixm@1d
			// or fixm@31d) refuses reclaim even when fields carry noise marks.
			if cand, ok := evalCandidateDynamicDiffsWithMarks(ctx, input, livePath, liveRawQuery, liveQuery, m, unmaskedN, unmaskedDiffs, opts, dynamicBindingSnapshot{}, markedFieldChecker{}); ok && cand.hasClockMismatch {
				continue
			}
			// Build set of unmarked body diffs so we enforce stricter rules on
			// unmarked diffs while STILL rejecting sensitive/secret/fixed-date
			// diffs on noise-marked body fields.
			unmarkedSet := make(map[string]struct{})
			for _, bf := range k.bodyDiffs(m.Spec.HTTPReq, input) {
				unmarkedSet[bf.diff.Path] = struct{}{}
			}
			if !reclaimBodyDiffsAllowed(ctx, input, livePath, liveRawQuery, liveQuery, m, unmaskedN, unmaskedDiffs, unmarkedSet, opts) {
				continue
			}
		}
		diffs, compared := bodyWordSkeletonDiffs(input.body, recordedBody(m.Spec.HTTPReq))
		if compared == 0 || diffs > 0 {
			continue
		}
		matching = append(matching, m)
	}
	if len(matching) == 0 {
		return nil
	}
	sort.SliceStable(matching, func(i, j int) bool {
		return recordedBefore(matching[i], matching[j])
	})
	for _, best := range matching {
		if !st.claimReclaimOnce(best.Name) {
			continue
		}
		if h.Logger != nil {
			pairs := h.headerPreferencePairsFor(mockDb)
			route := noticeRouteKey(input, best)
			if pairs != nil && pairs.EmitNoticeOnce("word_reclaim:"+route) {
				h.Logger.Info("http: served own recording once after an earlier call with different words claimed it",
					zap.String("route", route),
					zap.String("mock", best.Name))
			}
		}
		cp := *best
		return &cp
	}
	return nil
}

func looksLikeReclaimJWT(s string) bool {
	return len(s) >= 20 && strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2
}

func reclaimBodyDiffsAllowed(
	ctx context.Context,
	input *req,
	livePath, liveRawQuery string,
	liveQuery url.Values,
	m *models.Mock,
	unmaskedN strictNoise,
	unmaskedDiffs []strictField,
	unmarkedSet map[string]struct{},
	opts dynamicval.Options,
) bool {
	for _, f := range unmaskedDiffs {
		if f.clock || f.pattern != nil || f.why != "" {
			return false
		}
		// Non-body diffs (already validated against n in strictHeadDiff above):
		// allow only non-WHO headers; never reclaim across path/query/method diffs.
		if !strings.HasPrefix(f.diff.Path, "body.") {
			if strings.HasPrefix(f.diff.Path, "header.") {
				hk := strings.ToLower(strings.TrimPrefix(f.diff.Path, "header."))
				if isOutsideWriteWHOHeader(hk) || mismatch.IsSensitiveKey(hk) {
					return false
				}
				continue
			}
			return false
		}
		if f.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		bare := strings.TrimPrefix(f.diff.Path, "body.")
		recVal := strings.Trim(strings.TrimSpace(f.diff.Expected), "\"")
		liveVal := strings.Trim(strings.TrimSpace(f.diff.Actual), "\"")
		if isOutsideWriteProtectedBodyKey(bare) || mismatch.IsSensitiveKey(bare) {
			return false
		}
		if mismatch.LooksLikeSecretValue(recVal) || mismatch.LooksLikeSecretValue(liveVal) ||
			looksLikeReclaimJWT(recVal) || looksLikeReclaimJWT(liveVal) {
			return false
		}
		// Fixed-date / timestamp mismatch must ALWAYS be rejected (even when
		// the field is noise-marked or paired with other differing fields).
		if isDateOrTimestampLikePair(recVal, liveVal) {
			cand, ok := evalCandidateDynamicDiffsWithMarks(ctx, input, livePath, liveRawQuery, liveQuery, m, unmaskedN, []strictField{f}, opts, dynamicBindingSnapshot{}, markedFieldChecker{})
			if !ok || cand.hasClockMismatch {
				return false
			}
			continue
		}
		// Check for embedded differing fixed dates inside text fields.
		recDates := wordMaskDateRE.FindAllString(recVal, -1)
		liveDates := wordMaskDateRE.FindAllString(liveVal, -1)
		if len(recDates) > 0 || len(liveDates) > 0 {
			if len(recDates) != len(liveDates) {
				return false
			}
			for i := range recDates {
				if recDates[i] != liveDates[i] {
					v, _, _ := dynamicval.MatchFieldValueVerdict(bare, recDates[i], liveDates[i], opts)
					if v != dynamicval.VerdictAppMinted {
						return false
					}
				}
			}
		}
		_, isUnmarked := unmarkedSet[f.diff.Path]
		lm := maskTextNumbersCodesTimes(liveVal)
		rm := maskTextNumbersCodesTimes(recVal)
		if hasRealWordSkeleton(lm) && hasRealWordSkeleton(rm) && lm == rm {
			if isUnmarked {
				v, _, _ := dynamicval.MatchFieldValueVerdict(bare, recVal, liveVal, opts)
				if v == dynamicval.VerdictDifferent {
					return false
				}
			}
			continue
		}
		if !isUnmarked {
			// Noise-marked non-word scalar (already cleared of secrets, JWTs,
			// protected/sensitive keys, and fixed-date mismatches above).
			continue
		}
		// Unmarked non-word leaf: must be recognized by dynamicval with the
		// real field name and without clearing opts.IndexIncomplete.
		v, _, _ := dynamicval.MatchFieldValueVerdict(bare, recVal, liveVal, opts)
		if v != dynamicval.VerdictAppMinted {
			return false
		}
	}
	return true
}
