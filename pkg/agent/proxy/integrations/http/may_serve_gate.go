package http

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// errMayServeRefused is returned by h.claim when the single final MayServe gate
// refuses a candidate that bypassed a door's candidate filter. matchServing
// converts it to a clean non-consuming miss without retrying.
var errMayServeRefused = errors.New("http: refused by MayServe gate")

var httpFinalMayServeCalls atomic.Int64

func httpFinalMayServeCallCount() int64 {
	return httpFinalMayServeCalls.Load()
}

type httpMayServeStateKey struct{}

type httpMayServeState struct {
	db              integrations.MockMemDb
	input           *req
	headerNoise     map[string][]string
	userBodyNoise   map[string][]string
	urlNoise        []string
	isUserNoise     func(field string) bool
	isUserNoiseInit bool
	liveEntries     []integrations.ClearIDEntry
	liveReady       bool
	r5              *integrations.LearnedMarkRule5Lookup
	r5PoolLen       int
	verdict         map[*models.Mock]bool
}

func (s *httpMayServeState) userNoiseFn() func(string) bool {
	if s == nil {
		return nil
	}
	if !s.isUserNoiseInit {
		s.isUserNoiseInit = true
		if s.isUserNoise == nil {
			s.isUserNoise = buildHTTPMayServeUserNoiseCheck(s.headerNoise, s.userBodyNoise, s.urlNoise)
		}
	}
	return s.isUserNoise
}

func withHTTPMayServeState(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
) context.Context {
	if ctx == nil || input == nil {
		return ctx
	}
	st := &httpMayServeState{
		db:            mockDb,
		input:         input,
		headerNoise:   headerNoise,
		userBodyNoise: userBodyNoise,
		urlNoise:      urlNoise,
	}
	return context.WithValue(ctx, httpMayServeStateKey{}, st)
}

func sameMockMemDb(a, b integrations.MockMemDb) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func withHTTPMayServeStateFromStrictNoise(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	n strictNoise,
) context.Context {
	if ctx == nil || input == nil {
		return ctx
	}
	if prev := httpMayServeStateFrom(ctx); prev != nil && prev.input == input && sameMockMemDb(prev.db, mockDb) {
		return ctx
	}
	var isUserNoise func(string) bool
	if !n.body.Empty() || len(n.url) > 0 || len(n.header) > 0 || len(n.headerPats) > 0 {
		isUserNoise = func(field string) bool {
			return httpUserNoiseCoversFieldForStrict(field, "", "", n)
		}
	}
	st := &httpMayServeState{
		db:              mockDb,
		input:           input,
		isUserNoise:     isUserNoise,
		isUserNoiseInit: true,
	}
	return context.WithValue(ctx, httpMayServeStateKey{}, st)
}

func httpMayServeStateFrom(ctx context.Context) *httpMayServeState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(httpMayServeStateKey{}).(*httpMayServeState)
	return st
}

// buildHTTPMayServeUserNoiseCheck builds the IsUserNoisePlace predicate for
// MayServe from explicit user-configured noise only (keploy.yml header/body/url
// noise). It never inspects learned Mock.Spec.ReqBodyNoise or Mock.Noise.
func buildHTTPMayServeUserNoiseCheck(
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
) func(field string) bool {
	if len(headerNoise) == 0 && len(userBodyNoise) == 0 && len(urlNoise) == 0 {
		return nil
	}
	bodyLookup := matcher.NewNoiseLookup(userBodyNoise)
	headerSet := make(map[string]bool, len(headerNoise))
	for k := range headerNoise {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk != "" {
			headerSet[lk] = true
		}
	}
	hasURL := len(urlNoise) > 0
	return func(field string) bool {
		if field == "" {
			return false
		}
		switch {
		case strings.HasPrefix(field, "body."):
			return userBodyLookupCoversPair(bodyLookup, strings.TrimPrefix(field, "body."), "", "")
		case strings.HasPrefix(field, "path.") || strings.HasPrefix(field, "url.path."):
			return hasURL
		case strings.HasPrefix(field, "query.") || strings.HasPrefix(field, "url.query."):
			return hasURL
		case strings.HasPrefix(field, "header."):
			lk := strings.ToLower(strings.TrimPrefix(field, "header."))
			return headerSet[lk] && !defaultAutoFlakyHeaders[lk] && !isNonRankingHeader(lk)
		default:
			return userBodyLookupCoversPair(bodyLookup, field, "", "")
		}
	}
}

// httpURLMatchesRecordedExact reports whether live URL u has the exact same
// path and raw query as recorded URL string rawRec with zero allocations.
func httpURLMatchesRecordedExact(u *url.URL, rawRec string) bool {
	if u == nil {
		return rawRec == ""
	}
	rec := rawRec
	if idx := strings.Index(rec, "://"); idx >= 0 {
		rest := rec[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rec = rest[slash:]
		} else if q := strings.IndexByte(rest, '?'); q >= 0 {
			rec = rest[q:]
		} else {
			rec = ""
		}
	}
	recPath, recQuery := rec, ""
	if q := strings.IndexByte(rec, '?'); q >= 0 {
		recPath = rec[:q]
		recQuery = rec[q+1:]
	}
	if recPath == "" && (u.Path == "" || u.Path == "/") {
		return u.RawQuery == recQuery
	}
	return u.Path == recPath && u.RawQuery == recQuery
}

// httpInputAndMockAreByteEqual is the zero-allocation byte-equal fast path for
// httpFinalMayServe: when method, path, raw query, and body bytes match
// identically, MayServe has zero differing clear-text fields and returns true
// without JSON parsing or RecordedSetRanger scans.
func httpInputAndMockAreByteEqual(in *req, cand *models.Mock) bool {
	if in == nil || cand == nil || cand.Spec.HTTPReq == nil {
		return false
	}
	if in.method != string(cand.Spec.HTTPReq.Method) {
		return false
	}
	if string(in.body) != cand.Spec.HTTPReq.Body {
		return false
	}
	return httpURLMatchesRecordedExact(in.url, cand.Spec.HTTPReq.URL)
}

// httpFinalMayServe is HTTP/1.1's single final Rule 5 choke point before
// serving or confirming any non-byte-equal candidate. It delegates to shared
// integrations.MayServe / (*integrations.LearnedMarkRule5Lookup).MayServe,
// never consumes cand, caches per-call lookup state and verdicts on ctx for
// O(1) multi-candidate checks, and records every evaluation in
// httpFinalMayServeCalls.
func httpFinalMayServe(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	cand *models.Mock,
	pool []*models.Mock,
) bool {
	if cand == nil || isDryMatch(ctx) {
		return true
	}
	st := httpMayServeStateFrom(ctx)
	db := mockDb
	if db == nil && st != nil {
		db = st.db
	}
	in := input
	if in == nil && st != nil {
		in = st.input
	}
	if in == nil {
		return true
	}
	sameState := st != nil && st.input == in && sameMockMemDb(st.db, db)
	if sameState && st.verdict != nil {
		if allowed, ok := st.verdict[cand]; ok {
			return allowed
		}
	}

	httpFinalMayServeCalls.Add(1)
	if httpInputAndMockAreByteEqual(in, cand) {
		return true
	}

	var liveEntries []integrations.ClearIDEntry
	if st != nil && st.input == in {
		if !st.liveReady {
			st.liveEntries = extractHTTPClearValuesFromInput(in)
			st.liveReady = true
		}
		liveEntries = st.liveEntries
	} else {
		liveEntries = extractHTTPClearValuesFromInput(in)
	}
	if len(liveEntries) == 0 {
		return true
	}

	_, hasRanger := db.(integrations.RecordedSetRanger)
	shapeMocks := pool
	if hasRanger {
		shapeMocks = nil
	}

	if sameState {
		if st.r5 == nil || (!hasRanger && st.r5PoolLen == 0 && len(shapeMocks) > 0) {
			st.r5 = integrations.NewLearnedMarkRule5Lookup(
				db,
				models.HTTP,
				shapeMocks,
				extractHTTPClearValuesFromMock,
				integrations.DeliveredPIIMaskedFakes(db),
				st.userNoiseFn(),
			)
			st.r5PoolLen = len(shapeMocks)
		}
		st.r5.SetBareReceiptWrite(isHTTPDataFreeWrite(in, cand))
		allowed := st.r5.MayServe(cand, liveEntries)
		if st.verdict == nil {
			st.verdict = make(map[*models.Mock]bool, 8)
		}
		st.verdict[cand] = allowed
		return allowed
	}

	var isUserNoise func(string) bool
	if st != nil {
		isUserNoise = st.userNoiseFn()
	}
	return integrations.MayServe(integrations.MayServeConfig{
		DB:               db,
		Kind:             models.HTTP,
		ShapeMocks:       shapeMocks,
		Extract:          extractHTTPClearValuesFromMock,
		IsUserNoisePlace: isUserNoise,
		BareReceiptWrite: isHTTPDataFreeWrite(in, cand),
	}, cand, liveEntries)
}

func filterHTTPMayServeCandidates(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	cands []*models.Mock,
	pool []*models.Mock,
) []*models.Mock {
	if len(cands) == 0 {
		return cands
	}
	if input != nil {
		if prev := httpMayServeStateFrom(ctx); prev == nil || prev.input != input || !sameMockMemDb(prev.db, mockDb) {
			var inheritNoise func(string) bool
			if prev != nil {
				inheritNoise = prev.userNoiseFn()
			}
			ctx = context.WithValue(ctx, httpMayServeStateKey{}, &httpMayServeState{
				db:              mockDb,
				input:           input,
				isUserNoise:     inheritNoise,
				isUserNoiseInit: true,
			})
		}
	}
	var kept []*models.Mock
	for i, m := range cands {
		if httpFinalMayServe(ctx, mockDb, input, m, pool) {
			if kept != nil {
				kept = append(kept, m)
			}
			continue
		}
		if kept == nil {
			kept = make([]*models.Mock, 0, len(cands)-1)
			kept = append(kept, cands[:i]...)
		}
	}
	if kept == nil {
		return cands
	}
	return kept
}
