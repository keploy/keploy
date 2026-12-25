package http

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// selectClockPreferredDynamicCandidates ranks dynamic candidates by Date Rule
// V3: prefer candidates without a clock-distance mismatch ahead of mismatched
// ones while preserving non-date equal-leaf count and recorded order across
// both equal-date and same-clock-distance fits.
func selectClockPreferredDynamicCandidates(
	appCands []dynamicMatchCandidate,
	unclearCands []dynamicMatchCandidate,
	chooseOwn func([]dynamicMatchCandidate) []dynamicMatchCandidate,
) (chosen []dynamicMatchCandidate, isUnclear bool) {
	filter := func(in []dynamicMatchCandidate, pred func(dynamicMatchCandidate) bool) []dynamicMatchCandidate {
		var out []dynamicMatchCandidate
		for _, c := range in {
			if pred(c) {
				out = append(out, c)
			}
		}
		return out
	}

	if len(appCands) > 0 {
		if noMismatch := filter(appCands, func(c dynamicMatchCandidate) bool {
			return !c.hasClockMismatch
		}); len(noMismatch) > 0 {
			return chooseOwn(noMismatch), false
		}
		return chooseOwn(appCands), false
	}
	if len(unclearCands) > 0 {
		if noMismatch := filter(unclearCands, func(c dynamicMatchCandidate) bool {
			return !c.hasClockMismatch
		}); len(noMismatch) > 0 {
			return chooseOwn(noMismatch), true
		}
		return chooseOwn(unclearCands), true
	}
	return nil, false
}

// prevRepeatDateConflicts reports whether prevRec and candMock were recorded
// within two minutes of each other with two distinct plain calendar dates in
// the same URL segment or query parameter (for example today vs yesterday
// recorded in the same test). A repeated write of today must never consume
// yesterday's recording even when a replay time-of-day shift crosses midnight in
// an unrelated UTC offset.
func prevRepeatDateConflicts(prevRec, candMock *models.Mock) bool {
	if prevRec == nil || candMock == nil || prevRec == candMock {
		return false
	}
	if prevRec.Spec.HTTPReq == nil || candMock.Spec.HTTPReq == nil {
		return false
	}
	t1 := recordedTimestampOf(prevRec)
	t2 := recordedTimestampOf(candMock)
	if !t1.IsZero() && !t2.IsZero() {
		d := t2.Sub(t1)
		if d < 0 {
			d = -d
		}
		if d > 2*time.Minute {
			return false
		}
	}
	p1, q1 := recordedStrictURL(prevRec)
	p2, q2 := recordedStrictURL(candMock)
	if p1 != p2 {
		s1 := strings.Split(p1, "/")
		s2 := strings.Split(p2, "/")
		if len(s1) == len(s2) {
			for i := range s1 {
				if s1[i] == s2[i] {
					continue
				}
				if _, ok1 := parseHTTPPlainDate(s1[i]); ok1 {
					if _, ok2 := parseHTTPPlainDate(s2[i]); ok2 {
						return true
					}
				}
			}
		}
	}
	for k, v1 := range q1 {
		v2 := q2[k]
		if len(v1) != 1 || len(v2) != 1 || v1[0] == v2[0] {
			continue
		}
		if _, ok1 := parseHTTPPlainDate(v1[0]); ok1 {
			if _, ok2 := parseHTTPPlainDate(v2[0]); ok2 {
				return true
			}
		}
	}
	return false
}

func urlHasClockDateOrTime(input *req) bool {
	if input == nil || input.url == nil {
		return false
	}
	path := input.url.Path
	if strings.IndexByte(path, '2') >= 0 || strings.IndexByte(path, '1') >= 0 {
		segs := strings.Split(path, "/")
		for i, seg := range segs {
			if isClockDateOrTimeToken(seg) {
				return true
			}
			if i+2 < len(segs) && len(seg) == 4 && isAllASCIIDigits(seg) && len(segs[i+1]) <= 2 && len(segs[i+2]) <= 2 {
				if _, ok := parseDateFolderUint(seg, 4, 4, 1970, 2100); ok {
					if _, ok2 := parseDateFolderUint(segs[i+1], 1, 2, 1, 12); ok2 {
						if _, ok3 := parseDateFolderUint(segs[i+2], 1, 2, 1, 31); ok3 {
							return true
						}
					}
				}
			}
		}
	}
	if input.url.RawQuery != "" && (strings.IndexByte(input.url.RawQuery, '2') >= 0 || strings.IndexByte(input.url.RawQuery, '1') >= 0) {
		for _, vals := range input.url.Query() {
			for _, v := range vals {
				if isClockDateOrTimeToken(v) {
					return true
				}
			}
		}
	}
	return false
}

// requestHasClockDateOrTime performs a fast check for whether the live HTTP
// request carries a date or timestamp literal in its URL path, query, or small
// request body so non-date requests pay zero clock-override overhead.
func requestHasClockDateOrTime(input *req) bool {
	if input == nil {
		return false
	}
	if urlHasClockDateOrTime(input) {
		return true
	}
	if len(input.body) > 0 && len(input.body) <= 64<<10 &&
		(bytes.IndexByte(input.body, '2') >= 0 || bytes.IndexByte(input.body, '1') >= 0) {
		if bodyHasClockDateOrTimeToken(input.body, mediaTypeKey(input.header.Get("Content-Type"))) {
			return true
		}
	}
	return false
}

func isClockDateOrTimeToken(s string) bool {
	if len(s) < 8 || len(s) > 48 {
		return false
	}
	if _, ok := parseHTTPPlainDate(s); ok {
		return true
	}
	if isTimestampLikeString(s) {
		return true
	}
	if len(s) == 11 && (s[10] == '%' || s[10] == '*') {
		if _, ok := parseHTTPPlainDate(s[:10]); ok {
			return true
		}
	}
	return false
}

func bodyHasClockDateOrTimeToken(body []byte, mt string) bool {
	if mt == "application/x-www-form-urlencoded" {
		if vals, err := url.ParseQuery(string(body)); err == nil {
			for _, vs := range vals {
				for _, v := range vs {
					if isClockDateOrTimeToken(v) {
						return true
					}
				}
			}
		}
		return false
	}
	// Quick scan for quoted date/timestamp tokens or 10/13-digit epochs in JSON/text.
	for i := 0; i < len(body); i++ {
		if body[i] == '"' {
			start := i + 1
			end := start
			for end < len(body) && end-start <= 48 && body[end] != '"' && body[end] != '\\' {
				end++
			}
			if end < len(body) && body[end] == '"' && end-start >= 8 {
				if isClockDateOrTimeToken(string(body[start:end])) {
					return true
				}
			}
			i = end
			continue
		}
		if body[i] == '1' || body[i] == '2' {
			if i > 0 && ((body[i-1] >= '0' && body[i-1] <= '9') || body[i-1] == '.') {
				continue
			}
			end := i + 1
			for end < len(body) && body[end] >= '0' && body[end] <= '9' && end-i <= 14 {
				end++
			}
			n := end - i
			if n == 10 || n == 13 {
				if isTimestampLikeString(string(body[i:end])) {
					return true
				}
			}
			i = end - 1
		}
	}
	return false
}

func clockMovedFromFits(fits []*models.Mock, mockDb integrations.MockMemDb) bool {
	if len(fits) == 0 || fits[0] == nil {
		return false
	}
	recAt := recordedTimestampOf(fits[0])
	if recAt.IsZero() {
		return false
	}
	now := integrations.AppClockNow(mockDb, time.Now())
	shift := now.Sub(recAt)
	if shift < 0 {
		shift = -shift
	}
	return shift > dynamicval.DefaultOffsetTolerance
}

func httpDynamicValOptions(mockDb integrations.MockMemDb) (dynamicval.Options, *dynamicval.KnownSet, *dynamicval.KnownSet) {
	opts := integrations.DynamicValOptions(mockDb, time.Time{})
	setIdx, inboundIdx, _ := integrations.DynamicValOriginIndex(mockDb)
	return opts, setIdx, inboundIdx
}

func isKnownDateOrTimeForHTTP(val string, opts dynamicval.Options, inboundIdx *dynamicval.KnownSet) bool {
	if isInboundKnownDateOrTime(inboundIdx, val) {
		return true
	}
	if opts.IsKnownDate != nil && val != "" {
		if opts.IsKnownDate(val) {
			return true
		}
		if len(val) >= 10 {
			if _, ok := parseHTTPPlainDate(val[:10]); ok && opts.IsKnownDate(val[:10]) {
				return true
			}
		}
	}
	return false
}

func hasAnyKnownDateOrTimeLiveVal(opts dynamicval.Options, inboundIdx *dynamicval.KnownSet, liveVals []string) bool {
	if len(liveVals) == 0 || (opts.IsKnownDate == nil && inboundIdx == nil) {
		return false
	}
	for _, lv := range liveVals {
		if isKnownDateOrTimeForHTTP(lv, opts, inboundIdx) {
			return true
		}
	}
	return false
}

func isInboundKnownDateOrTime(inboundIdx *dynamicval.KnownSet, liveVal string) bool {
	if inboundIdx == nil || liveVal == "" {
		return false
	}
	if inboundIdx.FromOutside(liveVal) {
		return true
	}
	if len(liveVal) >= 10 {
		if _, ok := parseHTTPPlainDate(liveVal[:10]); ok && inboundIdx.FromOutside(liveVal[:10]) {
			return true
		}
	}
	return false
}

// sameCalendarDayAcrossClocks reports whether a and b fall on the same calendar
// date in UTC as well as in both timestamps' own locations.
func sameCalendarDayAcrossClocks(a, b time.Time) bool {
	au, bu := a.UTC(), b.UTC()
	if au.Year() != bu.Year() || au.Month() != bu.Month() || au.Day() != bu.Day() {
		return false
	}
	if al := a.Location(); al != nil && al != time.UTC {
		aa, ba := a.In(al), b.In(al)
		if aa.Year() != ba.Year() || aa.Month() != ba.Month() || aa.Day() != ba.Day() {
			return false
		}
	}
	if bl := b.Location(); bl != nil && bl != time.UTC && bl != a.Location() {
		ab, bb := a.In(bl), b.In(bl)
		if ab.Year() != bb.Year() || ab.Month() != bb.Month() || ab.Day() != bb.Day() {
			return false
		}
	}
	return true
}

// equalValueAtSameClockDistance reports whether a literal equal date or
// timestamp value stands at the same distance from recAt as from now under
// strict moving-time rules (<=10s, whole-step rounding, or same calendar day).
func equalValueAtSameClockDistance(val string, recAt, now time.Time) bool {
	return equalValueAtSameClockDistanceForField("", val, recAt, now)
}

func equalValueAtSameClockDistanceForField(fieldPath, val string, recAt, now time.Time) bool {
	if val == "" || recAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	valType := httpDateValueType(fieldPath, val, val, recAt, now)
	if rt, hasTime, _, ok := dynamicval.ParseUTCInstantTyped(val, valType, fieldPath); ok {
		if !hasTime || isHTTPMidnight(rt) {
			return sameCalendarDayDistanceInExactZones(rt.Format("2006-01-02"), rt.Format("2006-01-02"), recAt, now)
		}
		res := dynamicval.EvaluateMovingTimeTyped(val, valType, val, valType, recAt, now, dynamicval.Options{
			FieldName:  fieldPath,
			RecordedAt: recAt,
			Now:        now,
		})
		return res.Confirmed
	}
	if _, ok := parseHTTPPlainDate(val); ok {
		return sameCalendarDayDistanceInExactZones(val, val, recAt, now)
	}
	return true
}

// strictClockDistanceOverrideFits enforces the clock-distance precedence rule
// when an equal recording exists for a live request carrying a date or time:
//  1. If the live value came from the open test's own inbound request, the
//     equal recording wins and the clock is never asked.
//  2. Otherwise, if the equal recording stands at another distance from its
//     recording clock and another recording of the same call in pool stands at
//     the exact same clock distance, the clock decides and one notice per set
//     naming the clock is logged.
//  3. Otherwise, nil is returned so the caller serves the equal recording.
func (h *HTTP) strictClockDistanceOverrideFits(
	ctx context.Context,
	input *req,
	live destination,
	fits []*models.Mock,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	cachedDiffs map[*models.Mock][]strictField,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	if len(fits) == 0 || len(pool) <= len(fits) {
		return nil, nil, false, nil
	}
	eq := fits[0]
	if eq == nil || eq.Spec.HTTPReq == nil {
		return nil, nil, false, nil
	}
	eqRecAt := recordedTimestampOf(eq)
	if eqRecAt.IsZero() {
		return nil, nil, false, nil
	}
	baseOpts, _, inboundIdx := httpDynamicValOptions(mockDb)
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// A same-clock-distance recording may override an unused literally equal
	// recording ONLY when the calendar day moved between recording and replay
	// (never on a same-day replay).
	if sameCalendarDayAcrossClocks(eqRecAt, now) {
		return nil, nil, false, nil
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	servedTracker := servedInReplayFor(mockDb)
	bindings := bindingStore.snapshot(testStamp)
	eqServedInReplay := servedTracker.wasServedInReplay(eq.Name)
	hasEnvRewrites := envrewrite.Active(ctx)

	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}

	fitSet := make(map[*models.Mock]struct{}, len(fits))
	fitNames := make(map[string]struct{}, len(fits))
	for _, f := range fits {
		if f != nil {
			fitSet[f] = struct{}{}
			if f.Name != "" {
				fitNames[f.Name] = struct{}{}
			}
		}
	}
	eqOwn := own != nil && own(eq)

	eqIdx := -1
	for idx, pm := range pool {
		if pm == eq {
			eqIdx = idx
			break
		}
	}
	scanLimit := len(pool)
	if !eqServedInReplay && eqIdx >= 0 {
		// Date Rule V3: when the literal equal recording is still unserved,
		// only an unserved same-clock-distance recording standing EARLIER in
		// recorded order can win ahead of it. Calls arriving in recorded order
		// therefore stop immediately with zero comparisons.
		scanLimit = eqIdx
	}
	if scanLimit == 0 {
		return nil, nil, false, nil
	}

	var exactClockCands []dynamicMatchCandidate
	var fallbackClockCands []dynamicMatchCandidate
	for i := 0; i < scanLimit; i++ {
		m := pool[i]
		if i&63 == 0 && ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if _, isFit := fitSet[m]; isFit {
			continue
		}
		if m.Name != "" {
			if _, isFitName := fitNames[m.Name]; isFitName {
				continue
			}
		}
		if integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name) {
			continue
		}
		// A recording already served in this replay does not count as same
		// clock distance while the literal equal recording is still unserved.
		if !eqServedInReplay && servedTracker.wasServedInReplay(m.Name) {
			continue
		}
		if eqOwn && own != nil && !own(m) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
			continue
		}
		diffs, hasCached := cachedDiffs[m]
		if !hasCached {
			diffs = strictDiff(ctx, input, live, m, n)
			if cachedDiffs != nil {
				cachedDiffs[m] = diffs
			}
		}
		if len(diffs) == 0 {
			continue
		}
		onlyClockDiffs := true
		for _, f := range diffs {
			if !f.clock {
				onlyClockDiffs = false
				break
			}
		}
		if onlyClockDiffs {
			continue
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		// Clear IsKnownRecordedValue here because the live date/time literally
		// equals the earlier-day recording in fits[0]; keep IsKnownValue intact
		// so inbound request values and earlier answers stay strictly protected.
		opts.IsKnownRecordedValue = nil
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings)
		if !ok || !cand.allTimeDiffs || cand.hasClockMismatch || cand.hasSubDayStepTimeDiff || len(cand.liveVals) == 0 {
			continue
		}
		if hasAnyKnownDateOrTimeLiveVal(baseOpts, inboundIdx, cand.liveVals) {
			continue
		}
		eqDifferentDistance := false
		for i, lv := range cand.liveVals {
			fieldPath := ""
			if i < len(cand.fields) {
				fieldPath = cand.fields[i]
			}
			if !equalValueAtSameClockDistanceForField(fieldPath, lv, eqRecAt, now) {
				eqDifferentDistance = true
				break
			}
		}
		if !eqDifferentDistance {
			continue
		}
		if cand.exactTZTimeDiffs {
			exactClockCands = append(exactClockCands, cand)
		} else {
			fallbackClockCands = append(fallbackClockCands, cand)
		}
	}

	chosen := exactClockCands
	if len(chosen) == 0 {
		chosen = fallbackClockCands
	}
	if len(chosen) == 0 {
		return nil, nil, false, nil
	}

	if own != nil && len(chosen) > 1 {
		var owned []dynamicMatchCandidate
		for _, c := range chosen {
			if own(c.mock) {
				owned = append(owned, c)
			}
		}
		if len(owned) > 0 {
			chosen = owned
		}
	}

	candByMock := make(map[*models.Mock]dynamicMatchCandidate, len(chosen))
	candMocks := make([]*models.Mock, 0, len(chosen))
	for _, c := range chosen {
		candByMock[c.mock] = c
		candMocks = append(candMocks, c.mock)
	}
	candMocks, _ = preferFewerRedactedURLFits(input, candMocks, n.url)
	candMocks = preferLatestStartupBoot(candMocks, own, integrations.StartupCutoffOf(mockDb))
	if len(candMocks) == 0 {
		return nil, nil, false, nil
	}
	candMocks, rollbackHeader, emitHeaderNotice := h.rankFitsWithLoginPolicy(input, live, candMocks, own, mockDb, n)
	if len(candMocks) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}

	member := func(m *models.Mock) bool {
		_, ok := candByMock[m]
		return ok
	}
	picked, commit, answered := h.strictCursorPickURL(candMocks, own, mockDb, statefulMocks, n.url, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}
	if picked == nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}

	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == http.MethodGet || input.method == http.MethodHead) {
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
	if servedTracker != nil {
		servedTracker.recordServedInReplay(picked.Name)
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}

	cand := candByMock[picked]
	if bindingStore != nil && len(cand.pairs) > 0 {
		bindingStore.record(testStamp, cand.pairs)
	}
	if len(cand.pairs) > 0 {
		served, _ = applyDynamicEchoes(h.Logger, served, cand.pairs)
	}
	if served != nil {
		lk, hasLK := liveCallRepeatKey(input, live)
		bindingStore.recordLookalikeAnswer(testStamp, picked.Name, lk, hasLK, picked, served, cand.pairs)
	}
	pairsTracker := h.headerPreferencePairsFor(mockDb)
	if h.Logger != nil && pairsTracker != nil && pairsTracker.EmitNoticeOnce("dynamicval_clock_distance") {
		h.Logger.Info("HTTP replay notice: clock distance matched another recording instead of an equal date or time from an earlier day (reported once per set; values omitted)",
			zap.String("route", noticeRouteKey(input, served)),
			zap.String("mock", served.Name),
			zap.Strings("fields", cand.fields))
	}
	return served, nil, false, nil
}
