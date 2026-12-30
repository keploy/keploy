package http

import (
	"context"
	"encoding/json"
	nethttp "net/http"
	"regexp"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// v31323FlakyPresence caches models.FlakyPresenceExcusedHeaderNoise once at
// startup so per-call header comparison incurs zero map allocations when
// checking missing recorded headers under the v3.13.23 rule.
var v31323FlakyPresence = func() map[string]bool {
	raw := models.FlakyPresenceExcusedHeaderNoise()
	out := make(map[string]bool, len(raw))
	for k := range raw {
		out[strings.ToLower(k)] = true
	}
	return out
}()

// nonRankingChangedHeaders excludes trace/observability and RFC 9110
// hop-by-hop headers from ChangedValueCount so a flipping sampling flag or
// connection header never reorders a polling test (matching pkg/models
// HeaderRankCandidate contract).
func isNonRankingHeader(lk string) bool {
	if v31323FlakyPresence[lk] {
		return true
	}
	switch lk {
	case "newrelic", "sw8",
		"connection", "keep-alive", "proxy-connection",
		"transfer-encoding", "te", "trailer", "upgrade":
		return true
	default:
		return false
	}
}

// singleFitNoHeaderRankWork reports whether a single-fit call has zero login
// headers and zero changed/extra non-meaning headers (zero allocations).
func singleFitNoHeaderRankWork(live nethttp.Header, rec map[string]string, n strictNoise) bool {
	if n.unmaskMarks && !n.noiseStrict {
		n = strictNoiseWithoutUserMarks(n)
	}
	for hk, rv := range rec {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if models.IsLoginWallHeader(lk) {
			return false
		}
		lvs := live.Values(hk)
		if len(lvs) != 1 || lvs[0] != rv {
			return false
		}
	}
	for hk := range live {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if models.IsLoginWallHeader(lk) {
			return false
		}
		if _, exact := rec[hk]; exact {
			continue
		}
		if !outsideHasHeaderKeyCI(rec, lk) {
			return false
		}
	}
	return true
}

// buildLiveHeaderLower lowercases input.header once per call so ranking over N
// candidate recordings never rescans or sorts live headers inside the loop.
func buildLiveHeaderLower(hdr nethttp.Header) map[string]string {
	if len(hdr) == 0 {
		return nil
	}
	// Fast path: most HTTP requests have unique header keys.
	out := make(map[string]string, len(hdr))
	var multi map[string][]string
	for k, vs := range hdr {
		lk := strings.ToLower(k)
		if _, exists := out[lk]; exists {
			if multi == nil {
				multi = make(map[string][]string, 2)
			}
			if _, ok := multi[lk]; !ok {
				multi[lk] = []string{out[lk]}
			}
			multi[lk] = append(multi[lk], vs...)
			continue
		}
		if len(vs) == 1 {
			out[lk] = vs[0]
		} else if lk == "cookie" {
			out[lk] = strings.Join(vs, "; ")
		} else {
			out[lk] = strings.Join(vs, ",")
		}
	}
	for lk, vs := range multi {
		if lk == "cookie" {
			out[lk] = strings.Join(vs, "; ")
		} else {
			out[lk] = strings.Join(vs, ",")
		}
	}
	return out
}

// strictDestinationDiff returns only blocking container-identity diffs; a
// changed host or port alone never refuses a call (it ranks candidates and
// emits a one-per-set "host" notice instead).
func strictDestinationDiff(live destination, m *models.Mock) []models.MockFieldDiff {
	diffs := destinationDiff(live, m)
	if len(diffs) == 0 {
		return nil
	}
	var blocking []models.MockFieldDiff
	for _, d := range diffs {
		if d.Path == "host" {
			continue
		}
		blocking = append(blocking, d)
	}
	return blocking
}

func headerRankCandidateFor(live destination, liveH map[string]string, m *models.Mock, own bool, n strictNoise) models.HeaderRankCandidate {
	nonLoginHeaderNoise := n.header
	if !n.noiseStrict {
		nonLoginHeaderNoise = strictNoiseWithoutUserMarks(n).header
	}
	c := models.HeaderRankCandidate{
		OwnedByOpenTest: own,
		HostChanged:     !sameDestination(live, recordedDestination(m)),
	}
	if m == nil || m.Spec.HTTPReq == nil {
		return c
	}
	recHdr := m.Spec.HTTPReq.Header
	hasExemptMeta := len(m.Spec.Variables) > 0 || len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) > 0 || len(m.Spec.Clocks) > 0 || mockMadeWithPIIMasking(m)
	var k strictKnown
	var kInit bool
	ensureKnown := func() strictKnown {
		if !kInit {
			k = newStrictKnown(m, n, nil)
			kInit = true
		}
		return k
	}
	matchedLiveKeys := 0
	for hk, rv := range recHdr {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if models.IsLoginWallHeader(lk) {
			if n.header[lk] {
				continue
			}
		} else if nonLoginHeaderNoise[lk] {
			continue
		}
		lv, inLive := liveH[lk]
		if !inLive {
			continue
		}
		matchedLiveKeys++
		if models.IsLoginWallHeader(lk) {
			exempt := len(n.headerPats[lk]) > 0
			if !exempt && (hasExemptMeta || lk == "authorization" || strings.Contains(rv, "[REDACTED]") || authid.IsMasked(rv)) {
				exempt = isLoginHeaderExempt(m, ensureKnown(), lk, rv, n)
			}
			if !exempt {
				rn := models.NormalizeLoginWallValue(lk, rv)
				ln := models.NormalizeLoginWallValue(lk, lv)
				if rn == "" && ln == "" {
					continue
				}
				if rn == ln {
					c.LoginExact = append(c.LoginExact, models.HeaderLoginDiff{Header: lk, Recorded: rn, Live: ln})
				} else {
					c.LoginDiffs = append(c.LoginDiffs, models.HeaderLoginDiff{Header: lk, Recorded: rn, Live: ln})
				}
				continue
			}
		}
		if rv != lv {
			c.ChangedValueCount++
		}
	}
	// Count extra non-meaning live headers absent from recording for ranking
	// so exact header sets still outrank candidates missing a live header.
	if len(liveH) > matchedLiveKeys {
		for lk := range liveH {
			if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || isNonRankingHeader(lk) || models.IsRequestMeaningHeader(lk) {
				continue
			}
			if !hasHeaderKeyCI(recHdr, lk) {
				c.ChangedValueCount++
			}
		}
	}
	return c
}

func hasHeaderKeyCI(m map[string]string, lower string) bool {
	if _, ok := m[lower]; ok {
		return true
	}
	for k := range m {
		if strings.ToLower(k) == lower {
			return true
		}
	}
	return false
}

// rankHeaderFits orders fits using the shared pkg/models header-ranking rule:
// open test's recordings first -> equal header values & host first -> paired
// login token as preference (never a wall) -> fewer changed headers ->
// recorded order.
func (h *HTTP) rankHeaderFits(input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, func(), func(*models.Mock)) {
	if len(fits) == 0 {
		return fits, nil, nil
	}
	// Zero-allocation fast path for single-fit exact matches (no host change,
	// no login headers, no changed/extra non-meaning headers): avoids
	// allocating buildLiveHeaderLower and emitChangedHeadersOnce closure on
	// every single-fit strict call.
	if len(fits) == 1 && fits[0] != nil && fits[0].Spec.HTTPReq != nil &&
		sameDestination(live, recordedDestination(fits[0])) &&
		singleFitNoHeaderRankWork(input.header, fits[0].Spec.HTTPReq.Header, n) {
		return fits, nil, nil
	}
	liveH := buildLiveHeaderLower(input.header)
	pairs := h.headerPreferencePairsFor(mockDb)
	scope := live.host
	if scope == "" {
		scope = liveHost(input)
	}
	isOwned := func(m *models.Mock) bool {
		return own != nil && own(m)
	}

	// Fast path: single fit or non-stateful exact-match first fit in open test.
	if len(fits) == 1 {
		c0 := headerRankCandidateFor(live, liveH, fits[0], isOwned(fits[0]), n)
		var rb func()
		if pairs != nil && (len(c0.LoginExact) > 0 || len(c0.LoginDiffs) > 0) {
			_, rb = pairs.RankHeaderCandidates(scope, []models.HeaderRankCandidate{c0})
		}
		return fits, rb, func(served *models.Mock) {
			h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
		}
	}
	if fits[0].TestModeInfo.Consume != models.ConsumeCursorSaturate && (own == nil || isOwned(fits[0])) {
		c0 := headerRankCandidateFor(live, liveH, fits[0], isOwned(fits[0]), n)
		liveHasLogin := false
		for lk := range liveH {
			if models.IsLoginWallHeader(lk) {
				liveHasLogin = true
				break
			}
		}
		if !c0.HostChanged && c0.ChangedValueCount == 0 && len(c0.LoginDiffs) == 0 && (!liveHasLogin || len(c0.LoginExact) > 0) {
			var rb func()
			if pairs != nil && len(c0.LoginExact) > 0 {
				_, rb = pairs.RankHeaderCandidates(scope, []models.HeaderRankCandidate{c0})
			}
			return fits, rb, func(served *models.Mock) {
				h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
			}
		}
		// Fast path for repeated identical requests with a renewed, already-
		// paired login token (e.g. 200 identical GETs with Authorization):
		// when fits[0] is owned, same host, zero other changed headers, and
		// already paired, and no later candidate carries an exact login match
		// (checked without per-candidate allocations), fits[0] already wins.
		if !c0.HostChanged && c0.ChangedValueCount == 0 && len(c0.LoginDiffs) > 0 && pairs != nil && pairs.AllPaired(scope, c0.LoginDiffs) && !anyFitHasExactLogin(fits[1:], liveH) {
			return fits, nil, func(served *models.Mock) {
				h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
			}
		}
	}

	cands := make([]models.HeaderRankCandidate, len(fits))
	for i, m := range fits {
		cands[i] = headerRankCandidateFor(live, liveH, m, isOwned(m), n)
	}
	order, rb := pairs.RankHeaderCandidates(scope, cands)
	if len(order) == 0 {
		return fits, rb, func(served *models.Mock) {
			h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
		}
	}
	ranked := make([]*models.Mock, len(order))
	for i, idx := range order {
		ranked[i] = fits[idx]
	}
	return ranked, rb, func(served *models.Mock) {
		h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
	}
}

// rankHeaderVarHits applies the exact same shared header-ranking rule to
// variable-pass hits.
func (h *HTTP) rankHeaderVarHits(input *req, live destination, hits []*varHit, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*varHit, func(), func(*models.Mock)) {
	if len(hits) == 0 {
		return hits, nil, nil
	}
	mocks := make([]*models.Mock, len(hits))
	byMock := make(map[*models.Mock]*varHit, len(hits))
	for i, hit := range hits {
		mocks[i] = hit.mock
		byMock[hit.mock] = hit
	}
	rankedMocks, rb, emitNotice := h.rankHeaderFits(input, live, mocks, own, mockDb, n)
	out := make([]*varHit, 0, len(rankedMocks))
	for _, m := range rankedMocks {
		if hit, ok := byMock[m]; ok {
			out = append(out, hit)
		}
	}
	if len(out) == 0 {
		return hits, rb, emitNotice
	}
	return out, rb, emitNotice
}

// emitChangedHeadersOnce logs each changed non-meaning header name (and "host"
// if host/port changed) at most once per test set, naming ONLY the header name
// (plus secret-free recorded/live login labels when logins differ) and NEVER
// any raw token or header value.
func (h *HTTP) emitChangedHeadersOnce(pairs *models.HeaderPreferencePairs, input *req, live destination, liveH map[string]string, served *models.Mock, n strictNoise) {
	if h.Logger == nil || pairs == nil || served == nil || served.Spec.HTTPReq == nil {
		return
	}
	notices := pairs.ChangedNotices()
	if notices == nil {
		return
	}
	var changed []string
	if !sameDestination(live, recordedDestination(served)) {
		changed = append(changed, "host")
	}
	recHdr := served.Spec.HTTPReq.Header
	for hk, rv := range recHdr {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if lv, inLive := liveH[lk]; inLive && rv != lv {
			changed = append(changed, lk)
		}
	}
	for lk := range liveH {
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || isNonRankingHeader(lk) || models.IsRequestMeaningHeader(lk) {
			continue
		}
		if !hasHeaderKeyCI(recHdr, lk) {
			changed = append(changed, lk)
		}
	}
	cls, recLbl, liveLbl := classifyLoginForMock(input, served, n)
	crossLogin := cls == loginOtherKnown && recLbl != "" && liveLbl != "" && recLbl != liveLbl
	if len(changed) == 0 {
		if crossLogin {
			emitCrossLoginNoticeOnce(h.Logger, pairs, input, served, recLbl, liveLbl)
		}
		return
	}
	for _, name := range notices.ClaimAll(changed) {
		if crossLogin && models.IsRequestLoginHeader(name) {
			h.Logger.Info("http: served recording with changed header value",
				zap.String("header", name),
				zap.String("recorded_login", recLbl),
				zap.String("live_login", liveLbl))
			continue
		}
		h.Logger.Info("http: served recording with changed header value",
			zap.String("header", name))
	}
}

// anyFitHasExactLogin reports with zero allocations whether any candidate in
// fits has an exact login-header value matching liveH.
func anyFitHasExactLogin(fits []*models.Mock, liveH map[string]string) bool {
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		for hk, rv := range m.Spec.HTTPReq.Header {
			lk := strings.ToLower(hk)
			if !models.IsLoginWallHeader(lk) {
				continue
			}
			if lv, ok := liveH[lk]; ok {
				rn := models.NormalizeLoginWallValue(lk, rv)
				ln := models.NormalizeLoginWallValue(lk, lv)
				if rn != "" && rn == ln {
					return true
				}
			}
		}
	}
	return false
}

func filterExactLoginFits(fits []*models.Mock, liveH map[string]string) []*models.Mock {
	var out []*models.Mock
	for _, m := range fits {
		if anyFitHasExactLogin([]*models.Mock{m}, liveH) {
			out = append(out, m)
		}
	}
	return out
}

func httpAppZoneOf(ctx context.Context) *time.Location {
	return integrations.AppZoneOf(ctx)
}

func httpOutsideURLNoiseCoversPair(recVal, liveVal string, regs []*regexp.Regexp) bool {
	if len(regs) == 0 {
		return false
	}
	for _, re := range regs {
		if re != nil && re.MatchString(recVal) && re.MatchString(liveVal) {
			return true
		}
	}
	return false
}

func httpOutsideNoisePatternsCoverPair(pats []string, recVal, liveVal string) bool {
	if len(pats) == 0 {
		return true
	}
	if recVal == "" && liveVal == "" {
		return false
	}
	for _, pat := range pats {
		re, err := regexp.Compile(pat)
		if err == nil && re.MatchString(recVal) && re.MatchString(liveVal) {
			return true
		}
	}
	return false
}

func httpOutsideReqBodyNoiseMatches(noise map[string][]string, fieldPath string) bool {
	if len(noise) == 0 || fieldPath == "" {
		return false
	}
	if pats, ok := noise[fieldPath]; ok {
		return len(pats) == 0
	}
	lowPath := strings.ToLower(fieldPath)
	for k, pats := range noise {
		if len(pats) > 0 {
			continue
		}
		lk := strings.ToLower(k)
		if lk == lowPath || strings.HasPrefix(lowPath, lk+".") || strings.HasPrefix(lowPath, lk+"[") {
			return true
		}
	}
	return false
}

func httpOutsideReqBodyNoiseMatchesPair(noise map[string][]string, fieldPath, recVal, liveVal string) bool {
	if len(noise) == 0 || fieldPath == "" {
		return false
	}
	if pats, ok := noise[fieldPath]; ok {
		return httpOutsideNoisePatternsCoverPair(pats, recVal, liveVal)
	}
	lowPath := strings.ToLower(fieldPath)
	for k, pats := range noise {
		lk := strings.ToLower(k)
		if lk == lowPath {
			if httpOutsideNoisePatternsCoverPair(pats, recVal, liveVal) {
				return true
			}
			continue
		}
		if len(pats) == 0 && (strings.HasPrefix(lowPath, lk+".") || strings.HasPrefix(lowPath, lk+"[")) {
			return true
		}
	}
	return false
}

func httpOutsideURLFieldNoisedPair(m *models.Mock, path, recVal, liveVal string) bool {
	if m == nil || path == "" {
		return false
	}
	if httpOutsideReqBodyNoiseMatchesPair(m.Spec.ReqBodyNoise, path, recVal, liveVal) {
		return true
	}
	for _, entry := range m.Noise {
		if strings.EqualFold(entry, path) {
			return true
		}
	}
	return false
}

func httpOutsideBodyNoisedFieldFn(m *models.Mock, n strictNoise) func(string) bool {
	hasMockReqNoise := m != nil && len(m.Spec.ReqBodyNoise) > 0
	hasMockNoise := m != nil && len(m.Noise) > 0
	hasGlobalBody := !n.body.Empty() || len(n.userBodyNoiseRaw) > 0
	if !hasMockReqNoise && !hasMockNoise && !hasGlobalBody {
		return nil
	}
	return func(fieldPath string) bool {
		if fieldPath == "" {
			return false
		}
		trimmed := strings.TrimPrefix(fieldPath, "body.")
		if !n.body.Empty() {
			if _, pats, ok := n.body.Entry(trimmed); ok && len(pats) == 0 {
				return true
			}
			if fieldPath != trimmed {
				if _, pats, ok := n.body.Entry(fieldPath); ok && len(pats) == 0 {
					return true
				}
			}
		}
		if len(n.userBodyNoiseRaw) > 0 && httpOutsideReqBodyNoiseMatches(n.userBodyNoiseRaw, fieldPath) {
			return true
		}
		if hasMockReqNoise && httpOutsideReqBodyNoiseMatches(m.Spec.ReqBodyNoise, fieldPath) {
			return true
		}
		if hasMockNoise {
			for _, entry := range m.Noise {
				if strings.EqualFold(entry, fieldPath) {
					return true
				}
			}
		}
		return false
	}
}

func httpOutsideBodyNoisedFieldPairFn(m *models.Mock, n strictNoise) func(string, string, string) bool {
	hasMockReqNoise := m != nil && len(m.Spec.ReqBodyNoise) > 0
	hasMockNoise := m != nil && len(m.Noise) > 0
	hasGlobalBody := !n.body.Empty() || len(n.userBodyNoiseRaw) > 0
	if !hasMockReqNoise && !hasMockNoise && !hasGlobalBody {
		return nil
	}
	return func(fieldPath, recVal, liveVal string) bool {
		if fieldPath == "" {
			return false
		}
		trimmed := strings.TrimPrefix(fieldPath, "body.")
		if !n.body.Empty() {
			if n.body.Covers(trimmed, recVal, true) && n.body.Covers(trimmed, liveVal, true) {
				return true
			}
			if fieldPath != trimmed && n.body.Covers(fieldPath, recVal, true) && n.body.Covers(fieldPath, liveVal, true) {
				return true
			}
		}
		if len(n.userBodyNoiseRaw) > 0 && httpOutsideReqBodyNoiseMatchesPair(n.userBodyNoiseRaw, fieldPath, recVal, liveVal) {
			return true
		}
		if hasMockReqNoise && httpOutsideReqBodyNoiseMatchesPair(m.Spec.ReqBodyNoise, fieldPath, recVal, liveVal) {
			return true
		}
		if hasMockNoise {
			for _, entry := range m.Noise {
				if strings.EqualFold(entry, fieldPath) {
					return true
				}
			}
		}
		return false
	}
}

// stripClockBodyFields removes JSON body leaf paths governed by learned or
// user-declared clock rules so outsideToInsideClockMismatch still checks every
// remaining undeclared field in the payload without overriding explicit rules.
func stripClockBodyFields(raw string, clocks map[string]models.ClockOffset) string {
	if raw == "" || len(clocks) == 0 {
		return raw
	}
	hasBodyPath := false
	for p := range clocks {
		if p == "body" {
			return ""
		}
		if strings.HasPrefix(p, "body.") {
			hasBodyPath = true
		}
	}
	if !hasBodyPath {
		return raw
	}
	var doc any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return raw
	}
	for p := range clocks {
		if !strings.HasPrefix(p, "body.") {
			continue
		}
		deleteJSONDotPath(doc, strings.Split(strings.TrimPrefix(p, "body."), "."))
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return string(out)
}

func deleteJSONDotPath(node any, parts []string) {
	if len(parts) == 0 {
		return
	}
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	if len(parts) == 1 {
		delete(m, parts[0])
		return
	}
	if next, exists := m[parts[0]]; exists {
		deleteJSONDotPath(next, parts[1:])
	}
}

// outsideToInsideClockMismatch applies the shared outside-to-inside clock
// mismatch veto (pkg/agent/proxy/integrations/dynamicval) when a recording
// captured outside every test window is considered for a live call inside an
// open test. Returns true to veto/refuse m (reads and writes alike, even as
// the sole recording).
func outsideToInsideClockMismatch(ctx context.Context, input *req, m *models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) bool {
	return outsideToInsideClockMismatchWithPin(ctx, input, m, own, mockDb, n, nil)
}

func outsideToInsideClockMismatchWithPin(ctx context.Context, input *req, m *models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, pinOverride *dynamicval.ClockZonePin) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || mockDb == nil || isDryMatch(ctx) || provenswitch.On() {
		return false
	}
	if outsideCall, ok := outsideTestPinned(ctx); ok && outsideCall {
		return false
	}
	if integrations.OutsideTestView(mockDb) {
		return false
	}
	if own != nil && own(m) {
		return false
	}
	// Only veto recordings captured outside every test window (never another
	// test's recording). Outside recordings frequently carry LifetimePerTest on
	// disk (both reads and writes recorded outside every test window), so check
	// ownership/windows/pools rather than skipping LifetimePerTest blindly.
	if m.TestModeInfo.Lifetime == models.LifetimePerTest && !integrations.InBackground(mockDb, m.Name) {
		windows, _ := mockDb.(integrations.TestWindows)
		pools, _ := mockDb.(integrations.PoolMembership)
		owner, _ := mockDb.(integrations.TestOwnership)
		if !outsideMockBelongsToNoTest(m, owner, pools, windows) {
			return false
		}
	}
	openTest := ""
	if sv, ok := integrations.SequenceViewOf(mockDb); ok {
		openTest = sv.Test
	}
	if openTest == "" {
		if ot, ok := mockDb.(interface{ OpenTestCase() string }); ok {
			openTest = ot.OpenTestCase()
		}
	}
	if openTest == "" && own == nil {
		return false
	}
	recAt := m.Spec.ReqTimestampMock
	if recAt.IsZero() {
		return false
	}
	now := integrations.AppClockNow(mockDb, time.Now())

	var clocks map[string]models.ClockOffset
	if len(m.Spec.Clocks) > 0 || len(declaredClockFields(m, declaredIn(mockDb))) > 0 {
		clocks = clocksWith(m, declaredIn(mockDb))
	}

	recPath, recQuery := recordedStrictURL(m)
	livePath := ""
	if input.url != nil {
		livePath = input.url.Path
	}
	type outsideQueryPair struct {
		key  string
		rec  string
		live string
	}
	var urlRecVals, urlLiveVals []string
	var queryPairs []outsideQueryPair
	if recPath != livePath {
		_, pathClock := clocks["url.path"]
		_, pathClock2 := clocks["path"]
		pathNoised := httpOutsideURLFieldNoisedPair(m, "url.path", recPath, livePath) || httpOutsideURLNoiseCoversPair(recPath, livePath, n.url)
		if !pathClock && !pathClock2 && !pathNoised {
			urlRecVals = append(urlRecVals, recPath)
			urlLiveVals = append(urlLiveVals, livePath)
		}
	}
	if len(recQuery) > 0 && input.url != nil && input.url.RawQuery != "" {
		liveQuery := input.url.Query()
		if recPart, rKeys, rOK := extractPartitionedDateTuple(recQuery); rOK {
			if livePart, lKeys, lOK := extractPartitionedDateTuple(liveQuery); lOK && sameStringBoolSet(rKeys, lKeys) && recPart != livePart {
				urlRecVals = append(urlRecVals, recPart)
				urlLiveVals = append(urlLiveVals, livePart)
			}
		}
		for k, rvs := range recQuery {
			lvs := liveQuery[k]
			if len(rvs) == 1 && len(lvs) == 1 && rvs[0] != lvs[0] {
				if _, qClock := clocks["query."+k]; qClock {
					continue
				}
				if _, qClock2 := clocks["url.query."+k]; qClock2 {
					continue
				}
				qNoised := httpOutsideURLFieldNoisedPair(m, "url.query."+k, rvs[0], lvs[0]) ||
					httpOutsideURLFieldNoisedPair(m, "query."+k, rvs[0], lvs[0]) ||
					httpOutsideURLNoiseCoversPair(rvs[0], lvs[0], n.url)
				if !qNoised {
					queryPairs = append(queryPairs, outsideQueryPair{key: k, rec: rvs[0], live: lvs[0]})
				}
			}
		}
	}
	recBody := m.Spec.HTTPReq.Body
	liveBody := string(input.body)
	hasBodyDiff := false
	if recBody != "" && liveBody != "" && recBody != liveBody && len(recBody) <= 65536 && len(liveBody) <= 65536 {
		if len(clocks) > 0 {
			recBody = stripClockBodyFields(recBody, clocks)
			liveBody = stripClockBodyFields(liveBody, clocks)
		}
		if recBody != "" && liveBody != "" && recBody != liveBody {
			hasBodyDiff = true
		}
	}
	if len(urlRecVals) == 0 && len(queryPairs) == 0 && !hasBodyDiff {
		return false
	}
	opts := integrations.DynamicValOptions(mockDb, recAt)
	opts.AppZone = httpAppZoneOf(ctx)
	targetPin := opts.ClockZonePin
	if pinOverride != nil {
		targetPin = pinOverride
	}
	scratchPin := targetPin.Clone()
	if hasBodyDiff {
		bodyOpts := opts
		bodyOpts.ClockZonePin = scratchPin
		bodyOpts.IsNoisedField = httpOutsideBodyNoisedFieldFn(m, n)
		bodyOpts.IsNoisedFieldPair = httpOutsideBodyNoisedFieldPairFn(m, n)
		if dynamicval.OutsideToInsideClockMismatchWithOptions(recBody, recAt, liveBody, now, bodyOpts) {
			return true
		}
	}
	if len(queryPairs) > 0 {
		if scratchPin != nil {
			if _, _, pinned := scratchPin.Pair(); !pinned && len(queryPairs) > 1 {
				for _, qp := range queryPairs {
					qOpts := opts
					qOpts.ClockZonePin = scratchPin
					qOpts.FieldName = qp.key
					qOpts.IsNoisedField = nil
					qOpts.IsNoisedFieldPair = nil
					if dynamicval.TryPreScanNaiveClockZonePin(qp.rec, recAt, qp.live, now, qOpts) {
						break
					}
				}
			}
		}
		for _, qp := range queryPairs {
			qOpts := opts
			qOpts.ClockZonePin = scratchPin
			qOpts.FieldName = qp.key
			qOpts.IsNoisedField = nil
			qOpts.IsNoisedFieldPair = nil
			if dynamicval.OutsideToInsideClockMismatchWithOptions(qp.rec, recAt, qp.live, now, qOpts) {
				return true
			}
		}
	}
	if len(urlRecVals) > 0 {
		urlOpts := opts
		urlOpts.ClockZonePin = scratchPin
		urlOpts.IsNoisedField = nil
		urlOpts.IsNoisedFieldPair = nil
		if dynamicval.OutsideToInsideClockMismatchAnyWithOptions(urlRecVals, recAt, urlLiveVals, now, urlOpts) {
			return true
		}
	}
	if targetPin != nil && !targetPin.CommitFrom(scratchPin) {
		return true
	}
	return false
}

func filterOutsideToInsideClockFits(ctx context.Context, input *req, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) []*models.Mock {
	kept, _ := filterOutsideToInsideClockFitsWithPins(ctx, input, fits, own, mockDb, n)
	return kept
}

func filterOutsideToInsideClockFitsWithPins(ctx context.Context, input *req, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, map[*models.Mock]*dynamicval.ClockZonePin) {
	if len(fits) == 0 || input == nil || mockDb == nil || isDryMatch(ctx) || provenswitch.On() {
		return fits, nil
	}
	if outsideCall, ok := outsideTestPinned(ctx); ok && outsideCall {
		return fits, nil
	}
	if integrations.OutsideTestView(mockDb) {
		return fits, nil
	}
	if own != nil {
		hasNonOwn := false
		for _, m := range fits {
			if !own(m) {
				hasNonOwn = true
				break
			}
		}
		if !hasNonOwn {
			return fits, nil
		}
	}
	basePin := integrations.DynamicValClockZonePin(mockDb)
	var (
		kept         []*models.Mock
		survivorPins map[*models.Mock]*dynamicval.ClockZonePin
	)
	for i, m := range fits {
		candPin := basePin.Clone()
		if outsideToInsideClockMismatchWithPin(ctx, input, m, own, mockDb, n, candPin) {
			if kept == nil {
				kept = make([]*models.Mock, 0, len(fits)-1)
				kept = append(kept, fits[:i]...)
			}
			continue
		}
		if candPin != nil {
			if _, _, pinned := candPin.Pair(); pinned {
				if survivorPins == nil {
					survivorPins = make(map[*models.Mock]*dynamicval.ClockZonePin, len(fits))
				}
				survivorPins[m] = candPin
			}
		}
		if kept != nil {
			kept = append(kept, m)
		}
	}
	if kept == nil {
		kept = fits
	}
	return kept, survivorPins
}

func commitOutsideClockPinForServed(mockDb integrations.MockMemDb, pins map[*models.Mock]*dynamicval.ClockZonePin, picked *models.Mock) {
	if mockDb == nil || len(pins) == 0 || picked == nil {
		return
	}
	if candPin := pins[picked]; candPin != nil {
		if basePin := integrations.DynamicValClockZonePin(mockDb); basePin != nil {
			basePin.CommitFrom(candPin)
		}
	}
}

// filterLoginWallFits applies the shared per-host LoginWallIndex and 4-tier
// read selection order (pkg/models) to candidate recordings inside an open
// test (Rows 48, 54, 58, 64, 68). Outside every test, login headers only order
// candidates and never refuse.
func (h *HTTP) filterLoginWallFits(
	ctx context.Context,
	input *req,
	live destination,
	fits []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
) ([]*models.Mock, []string, models.LoginReadTier) {
	if len(fits) == 0 || input == nil || mockDb == nil || isDryMatch(ctx) || provenswitch.On() || integrations.MockReplaySession(mockDb) {
		return fits, nil, models.LoginReadTierRefused
	}
	if outsideCall, ok := outsideTestPinned(ctx); ok && outsideCall {
		return fits, nil, models.LoginReadTierRefused
	}
	sv, _ := integrations.SequenceViewOf(mockDb)
	openTest := sv.Test
	if openTest == "" {
		if ot, ok := mockDb.(interface{ OpenTestCase() string }); ok {
			openTest = ot.OpenTestCase()
		}
	}
	if openTest == "" && own != nil {
		if sched := integrations.RecordedWindowScheduleOf(mockDb); sched != nil {
			for _, m := range fits {
				if m != nil && own(m) && !m.Spec.ReqTimestampMock.IsZero() {
					if wi, _, ok := sched.OwnerOf(m.Spec.ReqTimestampMock, models.MockWindowEdgeSkew); ok {
						openTest = sched.Window(wi).TestCase
						break
					}
				}
			}
		}
	}
	if openTest == "" && own == nil {
		return fits, nil, models.LoginReadTierRefused
	}
	liveH := buildLiveHeaderLower(input.header)
	if len(liveH) == 0 {
		return fits, nil, models.LoginReadTierRefused
	}
	isNoise := func(lk string) bool {
		return n.header[lk] || len(n.headerPats[lk]) > 0
	}
	hasLoginWallLiveHeader := false
	for lk := range liveH {
		if models.IsLoginWallHeader(lk) && !isNoise(lk) {
			hasLoginWallLiveHeader = true
			break
		}
	}
	if !hasLoginWallLiveHeader {
		return fits, nil, models.LoginReadTierRefused
	}
	host := live.host
	if host == "" {
		host = liveHost(input)
	}
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	liveLedgerKey := liveLoginLedgerKey(host, liveH, isNoise)
	if oneLoginTr != nil && liveLedgerKey != "" {
		var unservedForLogin []*models.Mock
		for _, m := range fits {
			if m != nil && !oneLoginTr.wasServedForLiveLogin(liveLedgerKey, m.Name) {
				unservedForLogin = append(unservedForLogin, m)
			}
		}
		if len(unservedForLogin) > 0 {
			fits = unservedForLogin
		} else if lastRead := oneLoginTr.lastServedReadForLiveLogin(liveLedgerKey, fits); lastRead != nil {
			fits = []*models.Mock{lastRead}
		} else {
			return nil, nil, models.LoginReadTierRefused
		}
	}
	idx := httpLoginWallIndexFor(mockDb, fits)
	if idx == nil {
		if oneLoginTr != nil {
			var keptNoIdx []*models.Mock
			var wallRefused []string
			seenR := make(map[string]struct{}, 2)
			for _, m := range fits {
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if oneLoginTr.hasSeenRecordedLoginLive(host, liveH, m, nil, isNoise) {
					for hk := range m.Spec.HTTPReq.Header {
						lk := strings.ToLower(hk)
						if models.IsLoginWallHeader(lk) && !isNoise(lk) {
							if _, dup := seenR[lk]; !dup {
								seenR[lk] = struct{}{}
								wallRefused = append(wallRefused, lk)
							}
						}
					}
					continue
				}
				keptNoIdx = append(keptNoIdx, m)
			}
			if len(wallRefused) > 0 {
				return keptNoIdx, wallRefused, models.LoginReadTierRefused
			}
			if !provenswitch.On() && own != nil && len(keptNoIdx) > 0 && own(keptNoIdx[0]) && !keptNoIdx[0].TestModeInfo.Concurrent {
				return keptNoIdx, nil, models.LoginReadTierOwnRenewal
			}
		}
		return fits, nil, models.LoginReadTierRefused
	}
	matchedKeys := idx.MatchingLiveHeaders(host, liveH, isNoise)
	if len(matchedKeys) == 0 {
		// Unseen live logins/tenants (never recorded anywhere in the set) are
		// permitted unless the mock's own recorded login/tenant was already
		// seen live in this replay (which proves two distinct users/tenants).
		if oneLoginTr == nil {
			return fits, nil, models.LoginReadTierRefused
		}
		var keptNoMatch []*models.Mock
		var wallRefused []string
		seenR := make(map[string]struct{}, 2)
		for _, m := range fits {
			if m == nil || m.Spec.HTTPReq == nil {
				continue
			}
			if oneLoginTr.hasSeenRecordedLoginLive(host, liveH, m, idx, isNoise) {
				for hk := range m.Spec.HTTPReq.Header {
					lk := strings.ToLower(hk)
					if models.IsLoginWallHeader(lk) && !isNoise(lk) {
						if _, dup := seenR[lk]; !dup {
							seenR[lk] = struct{}{}
							wallRefused = append(wallRefused, lk)
						}
					}
				}
				continue
			}
			keptNoMatch = append(keptNoMatch, m)
		}
		if len(wallRefused) > 0 {
			return keptNoMatch, wallRefused, models.LoginReadTierRefused
		}
		if !provenswitch.On() && own != nil && len(keptNoMatch) > 0 && own(keptNoMatch[0]) && !keptNoMatch[0].TestModeInfo.Concurrent {
			return keptNoMatch, nil, models.LoginReadTierOwnRenewal
		}
		return fits, nil, models.LoginReadTierRefused
	}
	isMaskedOrSame := func(lk, recRaw, liveRaw string) bool {
		if authid.IsMasked(recRaw) || strings.Contains(recRaw, "[REDACTED]") {
			return true
		}
		rid, rk := authid.IdentityRecorded(recRaw, nil)
		lid, lkKind := authid.Identity(liveRaw)
		if rk != authid.KindUnknown && lkKind != authid.KindUnknown &&
			rk != authid.KindOpaque && lkKind != authid.KindOpaque &&
			rk == lkKind && rid == lid {
			return true
		}
		return false
	}
	hasDiffReadable := func(lk, recRaw, liveRaw string) bool {
		if authid.IsMasked(recRaw) || strings.Contains(recRaw, "[REDACTED]") {
			return false
		}
		rid, rk := authid.IdentityRecorded(recRaw, nil)
		lid, lkKind := authid.Identity(liveRaw)
		if rk != authid.KindUnknown && lkKind != authid.KindUnknown &&
			rk != authid.KindOpaque && lkKind != authid.KindOpaque &&
			rk == lkKind && rid != lid {
			return true
		}
		return false
	}
	liveInInbound := func(rawVal, normVal string) bool {
		return integrations.LiveValueInInboundOrigin(mockDb, rawVal, normVal)
	}
	anyDiffReadable := func(m *models.Mock, recLower map[string]string) bool {
		for lk, liveRaw := range liveH {
			if !models.IsLoginWallHeader(lk) || isNoise(lk) {
				continue
			}
			recRaw, ok := recLower[lk]
			if !ok || httpLoginHeaderRedactedForMock(m, lk, recRaw) || isMaskedOrSame(lk, recRaw, liveRaw) {
				continue
			}
			if models.HasDifferentReadableLoginUser(lk, recRaw, liveRaw) || hasDiffReadable(lk, recRaw, liveRaw) {
				return true
			}
		}
		return false
	}

	isRead := input.method == nethttp.MethodGet || input.method == nethttp.MethodHead
	cs, hasCursor := mockDb.(integrations.MockCursor)
	servedTracker := servedInReplayFor(mockDb)

	var tier1, tier2, tier3, tier4 []*models.Mock
	var refusedHeaders []string
	seenRef := make(map[string]struct{}, 2)
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		recLower := make(map[string]string, len(m.Spec.HTTPReq.Header))
		for hk, rv := range m.Spec.HTTPReq.Header {
			recLower[strings.ToLower(hk)] = rv
		}
		isOwnMock := own != nil && own(m)
		used := false
		if m.TestModeInfo.Lifetime == models.LifetimePerTest {
			if servedTracker != nil {
				used = servedTracker.wasServedInReplay(m.Name)
			}
			if !used && hasCursor && m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				used = cs.MockCursorIndex("http-login-served:"+m.Name, 2) > 0
			}
		}
		isMaskedForMock := func(lk, recRaw, liveRaw string) bool {
			return httpLoginHeaderRedactedForMock(m, lk, recRaw) || isMaskedOrSame(lk, recRaw, liveRaw)
		}
		isMaskedOrSameWithCookieForMock := func(lk, recRaw, liveRaw string) bool {
			if isMaskedForMock(lk, recRaw, liveRaw) {
				return true
			}
			return lk == "cookie" && idx.SameCookieLogin(host, liveRaw, recRaw)
		}
		hasDiffReadableForMock := func(lk, recRaw, liveRaw string) bool {
			if httpLoginHeaderRedactedForMock(m, lk, recRaw) {
				return false
			}
			return hasDiffReadable(lk, recRaw, liveRaw)
		}
		tier, hdrs := idx.ClassifyLoginReadCandidate(models.LoginReadQuery{
			Host:                     host,
			OpenTest:                 openTest,
			OwnedByOpenTest:          isOwnMock,
			Concurrent:               m.TestModeInfo.Concurrent,
			Used:                     used,
			IsWrite:                  !isRead,
			LiveLower:                liveH,
			RecLower:                 recLower,
			MatchedKeys:              matchedKeys,
			IsNoise:                  isNoise,
			IsMaskedOrSameUser:       isMaskedForMock,
			HasDifferentReadableUser: hasDiffReadableForMock,
			LiveInOpenTestInbound:    liveInInbound,
		})
		// Overlapping tests share their window's recordings with
		// Concurrent=true, which disables ownExclusive inside
		// ClassifyLoginReadCandidate. Preserve Tier 1 for unused same-login
		// own-view candidates and admit strictly-sequential overlapping
		// renewals (Tier 2) ONLY when both Evaluate(OwnedByOpenTest: true)
		// passes AND IsInTestRenewal confirms strict non-interleaving renewal
		// (fail-closed on missing windows, <3 tests, interleaved users,
		// multi-user overlap, tenant, inbound, and readable-user walls).
		if isOwnMock && m.TestModeInfo.Concurrent && !used {
			if tier == models.LoginReadTierFallbackWall &&
				models.SameLoginHeaders(liveH, recLower, isNoise, isMaskedOrSameWithCookieForMock) {
				tier = models.LoginReadTierOwnUnusedSame
			} else if tier == models.LoginReadTierRefused && !anyDiffReadable(m, recLower) {
				refused, _ := idx.Evaluate(models.LoginWallQuery{
					Host:                  host,
					OpenTest:              openTest,
					OwnedByOpenTest:       true,
					LiveLower:             liveH,
					RecLower:              recLower,
					MatchedKeys:           matchedKeys,
					IsNoise:               isNoise,
					IsMaskedOrSameUser:    isMaskedForMock,
					LiveInOpenTestInbound: liveInInbound,
				})
				if !refused && idx.IsInTestRenewal(models.LoginReadQuery{
					Host:                     host,
					OpenTest:                 openTest,
					OwnedByOpenTest:          true,
					Concurrent:               false,
					Used:                     false,
					IsWrite:                  !isRead,
					LiveLower:                liveH,
					RecLower:                 recLower,
					MatchedKeys:              matchedKeys,
					IsNoise:                  isNoise,
					IsMaskedOrSameUser:       isMaskedForMock,
					HasDifferentReadableUser: hasDiffReadableForMock,
					LiveInOpenTestInbound:    liveInInbound,
				}) {
					tier = models.LoginReadTierOwnRenewal
					hdrs = nil
				}
			}
		}
		switch tier {
		case models.LoginReadTierOwnUnusedSame:
			tier1 = append(tier1, m)
		case models.LoginReadTierOwnRenewal:
			tier2 = append(tier2, m)
		case models.LoginReadTierOwnRepeatSame:
			tier3 = append(tier3, m)
		case models.LoginReadTierFallbackWall:
			if m.TestModeInfo.Concurrent && !models.SameLoginHeaders(liveH, recLower, isNoise, isMaskedOrSameWithCookieForMock) {
				for _, lk := range matchedKeys {
					if _, dup := seenRef[lk]; !dup {
						seenRef[lk] = struct{}{}
						refusedHeaders = append(refusedHeaders, lk)
					}
				}
			} else if oneLoginTr != nil && oneLoginTr.hasSeenRecordedLoginLive(host, liveH, m, idx, isNoise) {
				for _, lk := range matchedKeys {
					if _, dup := seenRef[lk]; !dup {
						seenRef[lk] = struct{}{}
						refusedHeaders = append(refusedHeaders, lk)
					}
				}
			} else {
				tier4 = append(tier4, m)
			}
		default:
			for _, hdr := range hdrs {
				if _, dup := seenRef[hdr]; !dup {
					seenRef[hdr] = struct{}{}
					refusedHeaders = append(refusedHeaders, hdr)
				}
			}
		}
	}
	var kept []*models.Mock
	selectedTier := models.LoginReadTierRefused
	switch {
	case len(tier1) > 0:
		kept = tier1
		selectedTier = models.LoginReadTierOwnUnusedSame
	case len(tier2) > 0:
		kept = tier2
		selectedTier = models.LoginReadTierOwnRenewal
	case isRead && len(tier3) > 0:
		kept = tier3
		selectedTier = models.LoginReadTierOwnRepeatSame
	case len(tier4) > 0:
		kept = tier4
		selectedTier = models.LoginReadTierFallbackWall
	}
	if len(kept) == 0 && len(refusedHeaders) > 0 && openTest != "" && !provenswitch.On() {
		if oneLoginKept := h.filterOwnUnusedUnseenLoginCI(ctx, input, live, host, openTest, liveH, matchedKeys, fits, refusedHeaders, own, mockDb, idx, n, isRead, isNoise, isMaskedOrSame, anyDiffReadable, liveInInbound, servedTracker, cs, hasCursor); len(oneLoginKept) > 0 {
			kept = oneLoginKept
			selectedTier = models.LoginReadTierOwnRenewal
			refusedHeaders = nil
		}
	}
	if len(kept) == 0 && len(refusedHeaders) > 0 && h.Logger != nil {
		h.Logger.Warn("http: "+models.FormatLoginWallRefusalReason(refusedHeaders),
			zap.Strings("headers", refusedHeaders))
	}
	return kept, refusedHeaders, selectedTier
}

// filterOwnUnusedUnseenLoginCI implements the "one login in CI" rule inside an
// open test: when live login X arrives and the open test's unused own
// recording carries recorded login Y (non-tenant), allow serving on X's own
// ledger if and only if Y has NOT yet been seen live in this replay (and has
// not already been served on X's ledger). Once Y is seen live, X never gets
// Y's recording.
func (h *HTTP) filterOwnUnusedUnseenLoginCI(
	ctx context.Context,
	input *req,
	live destination,
	host string,
	openTest string,
	liveH map[string]string,
	matchedKeys []string,
	fits []*models.Mock,
	refusedHeaders []string,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	idx *models.LoginWallIndex,
	n strictNoise,
	isRead bool,
	isNoise func(string) bool,
	isMaskedOrSame func(lk, recRaw, liveRaw string) bool,
	anyDiffReadable func(m *models.Mock, recLower map[string]string) bool,
	liveInInbound func(rawVal, normVal string) bool,
	servedTracker *servedInReplayTracker,
	cs integrations.MockCursor,
	hasCursor bool,
) []*models.Mock {
	if input == nil || input.url == nil || len(fits) == 0 || own == nil {
		return nil
	}
	for _, rh := range refusedHeaders {
		if models.IsTenantWallHeader(rh) {
			return nil
		}
	}
	for lk, lv := range liveH {
		if !models.IsLoginWallHeader(lk) || isNoise(lk) {
			continue
		}
		if liveInInbound(lv, models.NormalizeLoginWallValue(lk, lv)) {
			return nil
		}
	}
	// For reads under one CI login, if an unused own recording's recorded
	// login has NOT been seen live in this replay, serve that next unused
	// recording before repeating a consumed exact match. The seen-live check
	// below still prevents stealing another user's recording once two users
	// have been seen live.
	tr := h.oneLoginCITrackerFor(mockDb)
	liveKey := liveLoginLedgerKey(host, liveH, isNoise)
	var out []*models.Mock
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil || !own(m) || m.TestModeInfo.Concurrent {
			continue
		}
		if m.TestModeInfo.Lifetime == models.LifetimePerTest {
			used := servedTracker != nil && servedTracker.wasServedInReplay(m.Name)
			if !used && hasCursor && m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				used = cs.MockCursorIndex("http-login-served:"+m.Name, 2) > 0
			}
			if used {
				continue
			}
		}
		// Never cross a tenant wall header on the candidate itself.
		hasTenantMismatch := false
		for hk, rv := range m.Spec.HTTPReq.Header {
			lk := strings.ToLower(hk)
			if !models.IsTenantWallHeader(lk) || isNoise(lk) {
				continue
			}
			if lv, ok := liveH[lk]; !ok || models.NormalizeLoginWallValue(lk, lv) != models.NormalizeLoginWallValue(lk, rv) {
				hasTenantMismatch = true
				break
			}
		}
		if hasTenantMismatch {
			continue
		}
		// Never override an overlapping-test-window wall refusal from idx when
		// the live login is a known recorded login in the overlapping window.
		// Non-overlapping background-vs-foreground or alternating-test timelines
		// are left to the seen-live check below so single-login CI can serve
		// the open test's unused own recording until the recorded login is
		// actually observed live.
		if idx != nil && len(matchedKeys) > 0 {
			recLower := make(map[string]string, len(m.Spec.HTTPReq.Header))
			for hk, rv := range m.Spec.HTTPReq.Header {
				recLower[strings.ToLower(hk)] = rv
			}
			if !anyDiffReadable(m, recLower) {
				isMaskedForMock := func(lk, recRaw, liveRaw string) bool {
					return httpLoginHeaderRedactedForMock(m, lk, recRaw) || isMaskedOrSame(lk, recRaw, liveRaw)
				}
				if idx.OpenTestOverlapsLiveLogin(models.LoginWallQuery{
					Host:                  host,
					OpenTest:              openTest,
					OwnedByOpenTest:       true,
					LiveLower:             liveH,
					RecLower:              recLower,
					MatchedKeys:           matchedKeys,
					IsNoise:               isNoise,
					IsMaskedOrSameUser:    isMaskedForMock,
					LiveInOpenTestInbound: liveInInbound,
				}) {
					continue
				}
			}
		}
		// When: if recorded login Y has already been seen live in this
		// replay, two users are proven; X must never receive Y's recording.
		if tr != nil && tr.hasSeenRecordedLoginLive(host, liveH, m, idx, isNoise) {
			continue
		}
		// When: on X's own ledger, skip recordings X already received
		// so X's next call advances to the next recording and extra calls stop.
		if tr != nil && liveKey != "" && tr.wasServedForLiveLogin(liveKey, m.Name) {
			continue
		}
		out = append(out, m)
	}
	return out
}

var httpNoiseHeaderPrefixes = [...]string{
	"header.",
	"request.header.",
	"req.header.",
}

var httpPIIHeaderPrefixes = [...]string{
	"header.", "headers.",
	"request.header.", "request.headers.",
	"req.header.", "req.headers.",
	"httpreq.header.", "httpreq.headers.",
	"http_req.header.", "http_req.headers.",
	"http2req.header.", "http2req.headers.",
	"http2_req.header.", "http2_req.headers.",
}

func httpHasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func httpASCIIContainsFold(s, needleLower string) bool {
	nl := len(needleLower)
	if nl == 0 {
		return true
	}
	if nl > len(s) {
		return false
	}
	first := needleLower[0]
	limit := len(s) - nl
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < nl; j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != needleLower[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func httpHeaderValueLooksMasked(val string) bool {
	if val == "" {
		return false
	}
	if strings.Contains(val, "[REDACTED]") || authid.IsMasked(val) {
		return true
	}
	return httpASCIIContainsFold(val, "redacted") ||
		httpASCIIContainsFold(val, "<masked>") ||
		httpASCIIContainsFold(val, "[masked]")
}

func httpNoiseEntryNamesHeader(pat, lowerKey string) bool {
	for _, pfx := range httpNoiseHeaderPrefixes {
		if len(pat) == len(pfx)+len(lowerKey) &&
			strings.EqualFold(pat[:len(pfx)], pfx) &&
			strings.EqualFold(pat[len(pfx):], lowerKey) {
			return true
		}
	}
	return false
}

func httpPIIFieldsNamesHeader(raw, lowerKey string) bool {
	rest := strings.TrimSpace(raw)
	if rest == "" || lowerKey == "" {
		return false
	}
	for rest != "" {
		var part string
		if idx := strings.IndexByte(rest, ','); idx >= 0 {
			part = rest[:idx]
			rest = rest[idx+1:]
		} else {
			part = rest
			rest = ""
		}
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if idx := strings.IndexByte(p, ':'); idx >= 0 {
			p = strings.TrimSpace(p[idx+1:])
		}
		for _, pfx := range httpPIIHeaderPrefixes {
			if len(p) == len(pfx)+len(lowerKey) &&
				strings.EqualFold(p[:len(pfx)], pfx) &&
				strings.EqualFold(p[len(pfx):], lowerKey) {
				return true
			}
		}
	}
	return false
}

func httpIsQuoteMetaByte(c byte) bool {
	switch c {
	case '\\', '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
		return true
	}
	return false
}

// httpAnchoredLiteralInValue checks whether pat is an exact anchored literal
// regex (^<QuoteMeta(lit)>$) and, if so, whether lit appears in val without
// compiling a regexp.
func httpAnchoredLiteralInValue(pat, val string) (matched, isLiteral bool) {
	if len(pat) < 3 || pat[0] != '^' || pat[len(pat)-1] != '$' {
		return false, false
	}
	bs := 0
	for i := len(pat) - 2; i >= 1 && pat[i] == '\\'; i-- {
		bs++
	}
	if bs%2 == 1 {
		return false, false
	}
	inner := pat[1 : len(pat)-1]
	hasEscape := false
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			if i+1 >= len(inner) || !httpIsQuoteMetaByte(inner[i+1]) {
				return false, false
			}
			hasEscape = true
			i++
			continue
		}
		if httpIsQuoteMetaByte(c) {
			return false, false
		}
	}
	if !hasEscape {
		return val != "" && strings.Contains(val, inner), true
	}
	var stackBuf [256]byte
	var buf []byte
	if len(inner) <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, len(inner))
	}
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' {
			i++
		}
		buf = append(buf, inner[i])
	}
	if len(buf) == 0 {
		return false, false
	}
	return val != "" && strings.Contains(val, string(buf)), true
}

// httpLoginHeaderRedactedForMock reports whether recorded header value val for
// lowercased login/credential header lowerKey on m was masked or redacted via
// literal placeholder, Mock.Noise pattern/header rule, or legacy PII-fields
// metadata when Mock.Noise is empty.
func httpLoginHeaderRedactedForMock(m *models.Mock, lowerKey, val string) bool {
	if httpHeaderValueLooksMasked(val) {
		return true
	}
	if m == nil {
		return false
	}
	if len(m.Noise) == 0 {
		if len(m.Spec.Metadata) == 0 || lowerKey == "" {
			return false
		}
		return httpPIIFieldsNamesHeader(m.Spec.Metadata[piiFieldsMetadataKey], lowerKey)
	}
	hasRegex := false
	for _, raw := range m.Noise {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		if lowerKey != "" && httpNoiseEntryNamesHeader(pat, lowerKey) {
			return true
		}
		if httpHasPrefixFold(pat, "header.") || httpHasPrefixFold(pat, "response.") || httpHasPrefixFold(pat, "resp.") {
			continue
		}
		if pat == raw {
			if matched, isLit := httpAnchoredLiteralInValue(raw, val); isLit {
				if matched {
					return true
				}
				continue
			}
		}
		hasRegex = true
	}
	if hasRegex {
		return isRecordedHeaderMasked(m, val)
	}
	return false
}

// mockHasDifferingLoginHeader reports whether m carries a login header whose
// normalized value differs from input so renewed-token reads are consumed on
// serve rather than kept for infinite repeats.
func mockHasDifferingLoginHeader(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	liveH := buildLiveHeaderLower(input.header)
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) || n.header[lk] || len(n.headerPats[lk]) > 0 {
			continue
		}
		if httpLoginHeaderRedactedForMock(m, lk, rv) {
			continue
		}
		lv, ok := liveH[lk]
		if !ok {
			continue
		}
		rn := models.NormalizeLoginWallValue(lk, rv)
		ln := models.NormalizeLoginWallValue(lk, lv)
		if rn != "" && ln != "" && rn != ln {
			return true
		}
	}
	return false
}
