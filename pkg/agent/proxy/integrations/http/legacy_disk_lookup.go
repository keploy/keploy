package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type httpExactDiskLookupOpts struct {
	headerNoise           map[string][]string
	bodyNoise             map[string][]string
	urlNoise              []string
	strictN               *strictNoise
	request               *http.Request
	diag                  *matchDiag
	lmiss                 *learnMiss
	allowInOpenTestLegacy bool
}

// isExactDiskHeaderNoise reports whether lower-case header lk is explicitly
// marked as noise in n or in m's learned request noise.
func isExactDiskHeaderNoise(lk string, n strictNoise, m *models.Mock) bool {
	if n.header[lk] || len(n.headerPats[lk]) > 0 {
		return true
	}
	if m != nil {
		for rn := range m.Spec.ReqBodyNoise {
			if strings.EqualFold(rn, "header."+lk) {
				return true
			}
		}
	}
	return false
}

// exactHTTPHeadersMatchWithNoise reports whether every non-ephemeral,
// non-noise-marked recorded header on m matches input.header verbatim and
// every non-noise-marked credential/login header matches bidirectionally
// (so a live Authorization, Cookie, or X-User-Id missing from m is never
// silently ignored).
func exactHTTPHeadersMatchWithNoise(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if lk == "host" || lk == "content-length" || lk == "user-agent" || lk == "accept-encoding" || lk == "connection" ||
			isOutsideLoginEphemeralHeader(lk) || isExactDiskHeaderNoise(lk, n, m) {
			continue
		}
		lvs := input.header.Values(hk)
		if len(lvs) == 0 {
			for lkIn, vs := range input.header {
				if strings.EqualFold(lkIn, hk) {
					lvs = vs
					break
				}
			}
		}
		if strings.Join(lvs, ", ") != rv {
			return false
		}
	}
	if len(n.header) == 0 && len(n.headerPats) == 0 && len(m.Spec.ReqBodyNoise) == 0 {
		return coldCacheCredentialHeadersEqual(m.Spec.HTTPReq.Header, input.header)
	}
	recCred := make(map[string]string, len(m.Spec.HTTPReq.Header))
	for k, v := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isColdCacheIdentityHeader(lk) && !isExactDiskHeaderNoise(lk, n, m) {
			recCred[k] = v
		}
	}
	liveCred := make(http.Header, len(input.header))
	for k, vs := range input.header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isColdCacheIdentityHeader(lk) && !isExactDiskHeaderNoise(lk, n, m) {
			liveCred[k] = vs
		}
	}
	return coldCacheCredentialHeadersEqual(recCred, liveCred)
}

// openTestOwnCallDiffersOnBarePersonPath catches single-segment bare-name
// person switches under a person collection segment (such as GET /users/alice
// recorded by the open test vs live GET /users/bob) in addition to
// coldCacheOwnCallDiffersOnPerson.
func openTestOwnCallDiffersOnBarePersonPath(input *req, live destination, db integrations.MockMemDb, diag *matchDiag) bool {
	if input == nil || input.url == nil {
		return false
	}
	differs := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil || !strings.EqualFold(strings.TrimSpace(string(m.Spec.HTTPReq.Method)), strings.TrimSpace(input.method)) {
			return false
		}
		if !sameDestination(live, recordedDestination(m)) {
			return false
		}
		recPath, _ := recordedStrictURL(m)
		recSegs := strings.Split(strings.Trim(normalizeExactPath(recPath), "/"), "/")
		liveSegs := strings.Split(strings.Trim(normalizeExactPath(input.url.Path), "/"), "/")
		if len(recSegs) != len(liveSegs) || len(recSegs) < 2 {
			return false
		}
		diffIdx := -1
		for i := range recSegs {
			if recSegs[i] != liveSegs[i] {
				if diffIdx >= 0 {
					return false
				}
				diffIdx = i
			}
		}
		if diffIdx <= 0 {
			return false
		}
		return isColdCachePersonCollectionSegment(recSegs[diffIdx-1]) &&
			coldCacheValueDiffIsPerson(recSegs[diffIdx], liveSegs[diffIdx], true)
	}
	owner, hasOwner := db.(integrations.TestOwner)
	if diag != nil && diag.closest != nil && (!hasOwner || owner.OwnedByOpenTest(diag.closest)) && differs(diag.closest) {
		return true
	}
	if hasOwner {
		if ptm, okP := db.(interface {
			GetPerTestMocksInWindow() ([]*models.Mock, error)
		}); okP {
			if perTest, err := ptm.GetPerTestMocksInWindow(); err == nil {
				for _, m := range perTest {
					if m != nil && m.Kind == models.HTTP && owner.OwnedByOpenTest(m) && differs(m) {
						return true
					}
				}
			}
		}
	}
	return false
}

// openTestHasUnusedOwnHTTPCallOnRoute reports whether the open test still
// holds an unused own HTTP recording of the same method, exact destination,
// and normalized path as input. Used to stop open-test legacy write lookup
// from stealing another test's write when the open test has its own changed
// write pending.
func openTestHasUnusedOwnHTTPCallOnRoute(db integrations.MockMemDb, input *req, live destination) bool {
	if db == nil || input == nil || input.url == nil {
		return false
	}
	owner, hasOwner := db.(integrations.TestOwner)
	if !hasOwner {
		return false
	}
	ptm, okP := db.(interface {
		GetPerTestMocksInWindow() ([]*models.Mock, error)
	})
	if !okP {
		return false
	}
	perTest, err := ptm.GetPerTestMocksInWindow()
	if err != nil || len(perTest) == 0 {
		return false
	}
	livePath := normalizeExactPath(input.url.Path)
	spent, hasSpent := db.(integrations.SpentReader)
	for _, m := range perTest {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || !owner.OwnedByOpenTest(m) {
			continue
		}
		if hasSpent && spent.Spent(m) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(string(m.Spec.HTTPReq.Method)), strings.TrimSpace(input.method)) {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		mp, ok := recordedURLPath(m.Spec.HTTPReq.URL)
		if !ok || normalizeExactPath(mp) != livePath {
			continue
		}
		return true
	}
	return false
}

// legacyDiskExactHTTPRequestKey builds a full-request cache key (method, exact
// host+port, container key, normalized path, sorted query, body digest, and
// canonical non-ephemeral non-noise headers) suitable for
// FindExactAppStartDiskMock miss memoization without colliding distinct hosts,
// ports, or requests on the same route.
func legacyDiskExactHTTPRequestKey(input *req, live destination, n strictNoise) string {
	if input == nil || input.url == nil {
		return ""
	}
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(input.method))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(strings.ToLower(live.host)))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(strings.ToLower(live.key)))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(normalizeExactPath(input.url.Path)))
	_, _ = hasher.Write([]byte{0})
	q := input.url.Query()
	if len(q) > 0 {
		qKeys := make([]string, 0, len(q))
		for k := range q {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		for _, k := range qKeys {
			_, _ = hasher.Write([]byte(k))
			_, _ = hasher.Write([]byte{'='})
			_, _ = hasher.Write([]byte(strings.Join(q[k], ", ")))
			_, _ = hasher.Write([]byte{0})
		}
	}
	_, _ = hasher.Write([]byte{1})
	_, _ = hasher.Write(input.body)
	_, _ = hasher.Write([]byte{2})
	if len(input.header) > 0 {
		hKeys := make([]string, 0, len(input.header))
		lowerVals := make(map[string]string, len(input.header))
		for hk, vs := range input.header {
			lk := strings.ToLower(strings.TrimSpace(hk))
			if lk == "host" || lk == "content-length" || lk == "user-agent" || lk == "accept-encoding" || lk == "connection" ||
				isOutsideLoginEphemeralHeader(lk) || isExactDiskHeaderNoise(lk, n, nil) {
				continue
			}
			if _, seen := lowerVals[lk]; !seen {
				hKeys = append(hKeys, lk)
			}
			lowerVals[lk] = strings.Join(vs, ", ")
		}
		sort.Strings(hKeys)
		for _, lk := range hKeys {
			_, _ = hasher.Write([]byte(lk))
			_, _ = hasher.Write([]byte{':'})
			_, _ = hasher.Write([]byte(lowerVals[lk]))
			_, _ = hasher.Write([]byte{0})
		}
	}
	return "http-start:" + hex.EncodeToString(hasher.Sum(nil))
}

// tryFindLegacyOrAppStartDiskMock is the single shared HTTP exact disk lookup
// for app-start recordings (before the first test) and pre-lifetime-tag
// recordings (at start, in gaps between tests, and on open-test misses in
// default mode).
//
// It requires an exact destination match (tier 0: same host and port; renamed
// hosts and moved ports fall through to the second look where host-tier
// ranking applies), excludes recordings with declared variables, open-at-stop
// faults, or refused Expect: 100-continue handshakes, respects noise-marked
// headers, enforces bidirectional login/credential header equality, and inside
// an open test enforces coldCacheMissAllowsLookup, person-diff refusal, and
// unused-own-write refusal.
func (h *HTTP) tryFindLegacyOrAppStartDiskMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	opts httpExactDiskLookupOpts,
) (*models.Mock, error) {
	if mockDb == nil || input == nil || input.url == nil || isDryMatch(ctx) {
		return nil, nil
	}
	if !integrations.ExactServing(mockDb) && integrations.RecordedWindowScheduleOf(mockDb) == nil {
		return nil, nil
	}
	outside := integrations.OutsideTestView(mockDb)
	if outside {
		beforeFirst := integrations.MarkCallRound(mockDb).BeforeFirstTest()
		if !beforeFirst && (provenswitch.On() || integrations.StatesLifetimes(mockDb, models.HTTP)) {
			return nil, nil
		}
	} else {
		if !opts.allowInOpenTestLegacy || provenswitch.On() || integrations.StatesLifetimes(mockDb, models.HTTP) {
			return nil, nil
		}
		if opts.diag != nil && (opts.diag.answered != nil || opts.diag.variable != nil) {
			return nil, nil
		}
		if !coldCacheMissAllowsLookup(opts.lmiss) {
			return nil, nil
		}
		if coldCacheOwnCallDiffersOnPerson(input, live, mockDb, opts.diag) || openTestOwnCallDiffersOnBarePersonPath(input, live, mockDb, opts.diag) {
			return nil, nil
		}
	}

	isRead := input.method == http.MethodGet || input.method == http.MethodHead || isReadOnlyHTTPInput(input)
	if !outside && !isRead && openTestHasUnusedOwnHTTPCallOnRoute(mockDb, input, live) {
		return nil, nil
	}

	var strictN strictNoise
	if opts.strictN != nil {
		strictN = *opts.strictN
	} else {
		strictN = h.newStrictNoiseFor(ctx, input, opts.headerNoise, opts.bodyNoise, opts.urlNoise).withSources(mockDb)
	}

	target := strings.Join(input.header.Values(amzTargetHeader), ",")
	reqKeys := RequestKeysOf(input.method, input.url.Path, target, false)
	reqKey := legacyDiskExactHTTPRequestKey(input, live, strictN)
	livePath := normalizeExactPath(input.url.Path)
	liveQuery := input.url.Query()

	hit, err := integrations.FindExactAppStartDiskMock(mockDb, integrations.AppStartDiskLookup{
		Kind:                  models.HTTP,
		Keys:                  reqKeys,
		RequestKey:            reqKey,
		IsRead:                isRead,
		RepeatWriteAtStart:    true,
		RepeatWriteInGap:      true,
		AllowInOpenTestLegacy: opts.allowInOpenTestLegacy,
		Logger:                h.Logger,
		Equal: func(cand *models.Mock) bool {
			if cand == nil || cand.Kind != models.HTTP || cand.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(cand) {
				return false
			}
			if models.IsMessageDelivery(cand) || hasVariables(cand) || isOpenAtStop(cand) || isExpectContinueRefused(cand) {
				return false
			}
			if string(cand.Spec.HTTPReq.Method) != input.method {
				return false
			}
			rmPath, okP := recordedURLPath(cand.Spec.HTTPReq.URL)
			if !okP || normalizeExactPath(rmPath) != livePath {
				return false
			}
			// Require exact destination (tier 0: same host and port). Distinct
			// hosts (-1) and distinct ports on the same host (tier 1, e.g.
			// localhost:8081 vs localhost:8082) never mix here; renamed hosts
			// and moved ports fall through to the second look.
			if outsideWriteHostTier(live, cand, true) != 0 {
				return false
			}
			if !bytes.Equal(recordedBody(cand.Spec.HTTPReq), input.body) {
				return false
			}
			if !recordedQueryEqual(cand.Spec.HTTPReq.URL, cand.Spec.HTTPReq.URLParams, liveQuery) {
				return false
			}
			if !exactHTTPHeadersMatchWithNoise(input, cand, strictN) {
				return false
			}
			// Stated per-test recordings from unbegun future tests stay
			// off-limits, and under KEPLOY_PROVEN=1 unbegun test-owned
			// recordings stay off-limits even when untagged.
			if (provenswitch.On() || (cand.StatesLifetime() && cand.TestModeInfo.Lifetime == models.LifetimePerTest)) && !isHTTPOutsideSafeExactMock(mockDb, cand) {
				return false
			}
			return true
		},
	})
	if err != nil || hit == nil {
		return nil, err
	}
	served, respErr := withResponse(hit)
	if respErr != nil {
		return nil, respErr
	}
	if st := servedInReplayFor(mockDb); st != nil && hit.Name != "" {
		st.recordServedWithDateSig(hit.Name, liveReadDateSignature(input))
	}
	if !outside {
		ownerTest := ""
		if ow, okOw := mockDb.(interface {
			OwnerOf(string) (string, bool)
		}); okOw {
			ownerTest, _ = ow.OwnerOf(hit.Name)
		}
		shape := input.method + " " + input.url.Path
		if opts.request != nil {
			if s := shapeSummary(opts.request); s != "" {
				shape = s
			}
		}
		if integrations.RecordColdCacheRead(mockDb, models.HTTP, shape, ownerTest, hit.Name) && h.Logger != nil {
			h.Logger.Info("http: legacy disk lookup "+integrations.FormatColdCacheReadMessage(ownerTest),
				zap.String("call", shape),
				zap.String("mock", hit.Name),
				zap.String("ownerTest", ownerTest))
		}
	}
	return served, nil
}
