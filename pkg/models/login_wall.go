package models

import (
	"crypto/sha256"
	"sort"
	"strings"
	"time"
)

// RequestTenantHeaders is the shared list of lowercased tenant and user
// identity headers guarded by the cross-recording login wall across HTTP/1.1,
// HTTP/2, and gRPC.
var RequestTenantHeaders = []string{
	"x-tenant",
	"x-tenant-id",
	"x-org-id",
	"x-account-id",
	"x-workspace-id",
	"x-customer-id",
	"x-company-id",
	"x-project-id",
	"x-namespace",
	"x-forwarded-user",
	"x-user-id",
}

var requestTenantHeaderSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(RequestTenantHeaders))
	for _, h := range RequestTenantHeaders {
		m[h] = struct{}{}
	}
	return m
}()

// IsTenantWallHeader reports whether name (case-insensitive, trimmed) is a
// tenant or user identity header guarded by the shared login wall.
func IsTenantWallHeader(name string) bool {
	_, ok := requestTenantHeaderSet[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// IsLoginWallHeader reports whether name (case-insensitive, trimmed) is a
// login, cookie, or tenant header guarded by the shared login wall.
// Rotating AWS session tokens (x-amz-security-token) are excluded.
func IsLoginWallHeader(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" || n == "x-amz-security-token" {
		return false
	}
	return IsRequestLoginHeader(n) || n == "cookie" || IsTenantWallHeader(n)
}

// LoadBalancerCookieNames is the closed list of lowercased load-balancer
// stickiness cookies excluded from login-wall cookie comparisons. Any cookie
// name outside this list counts as a login cookie.
var LoadBalancerCookieNames = []string{
	"awsalb",
	"awsalbcors",
	"awsalbtg",
	"awsalbtgcors",
	"gclb",
	"arraffinity",
	"arraffinitysamesite",
}

var loadBalancerCookieSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(LoadBalancerCookieNames))
	for _, c := range LoadBalancerCookieNames {
		m[c] = struct{}{}
	}
	return m
}()

// IsLoadBalancerCookieName reports whether cookieName (case-insensitive,
// trimmed) is on the closed load-balancer cookie exclusion list.
func IsLoadBalancerCookieName(cookieName string) bool {
	_, ok := loadBalancerCookieSet[strings.ToLower(strings.TrimSpace(cookieName))]
	return ok
}

// NormalizeLoginWallCookie strips closed-list load-balancer stickiness cookies
// from a Cookie header value while keeping every other cookie intact.
// Returns "" if no non-LB cookie remains.
func NormalizeLoginWallCookie(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, ";")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		name := p
		if eq := strings.IndexByte(p, '='); eq >= 0 {
			name = strings.TrimSpace(p[:eq])
		}
		if IsLoadBalancerCookieName(name) {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "; ")
}

// LooksMaskedLoginValue reports whether rawVal carries a conventional
// placeholder mask for a redacted login credential.
func LooksMaskedLoginValue(rawVal string) bool {
	if strings.Contains(rawVal, "***") {
		return true
	}
	low := strings.ToLower(rawVal)
	return strings.Contains(low, "redacted") || strings.Contains(low, "<masked>") || strings.Contains(low, "[masked]")
}

// NormalizeLoginWallValue canonicalizes a raw header value for login-wall
// indexing and comparison. Returns "" for empty, LB-only cookie, or masked
// placeholder values.
func NormalizeLoginWallValue(lowerHeader, rawVal string) string {
	v := strings.TrimSpace(rawVal)
	if v == "" || LooksMaskedLoginValue(v) {
		return ""
	}
	if lowerHeader == "cookie" {
		v = NormalizeLoginWallCookie(v)
		if v == "" || LooksMaskedLoginValue(v) {
			return ""
		}
	}
	return v
}

// NormalizeLoginWallHost canonicalizes a host/authority key for per-host
// login-wall indexing.
func NormalizeLoginWallHost(host string) string {
	s := strings.TrimSpace(host)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if _, after, ok := strings.Cut(s, "@"); ok {
		s = after
	}
	if i := strings.IndexAny(s, "/?# \t\r\n"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

const minSequentialRenewalTests = 3

type loginWallScopeKey struct {
	host   string
	header string
}

type loginWallValueStats struct {
	minReqTime    time.Time
	maxReqTime    time.Time
	windowIndices map[int]struct{}
	outsideTest   bool
}

// LoginWallIndex stores SHA-256 hashes and recorded-window statistics for all
// non-redacted login, cookie, and tenant header values across a recorded set,
// scoped per (host, header). Once Finalize is called, all read methods are
// lock-free and safe for concurrent use across HTTP/1.1, HTTP/2, and gRPC.
type LoginWallIndex struct {
	sched          *WindowSchedule
	windowOverlaps [][]int
	byScope        map[loginWallScopeKey]map[[32]byte]*loginWallValueStats
	finalized      bool
}

// NewLoginWallIndex creates an empty login-wall index backed by sched (the
// set's recorded test windows, selected or unselected; may be nil).
func NewLoginWallIndex(sched *WindowSchedule) *LoginWallIndex {
	return &LoginWallIndex{
		sched:   sched,
		byScope: make(map[loginWallScopeKey]map[[32]byte]*loginWallValueStats, 8),
	}
}

func (idx *LoginWallIndex) matchingWindowIndices(reqTime time.Time) []int {
	if idx == nil || idx.sched == nil || idx.sched.Len() == 0 || reqTime.IsZero() {
		return nil
	}
	var out []int
	n := idx.sched.Len()
	for i := 0; i < n; i++ {
		w := idx.sched.Window(i)
		if w.Start.IsZero() {
			continue
		}
		if reqTime.Before(w.Start) {
			break
		}
		if w.End.IsZero() || !reqTime.After(w.End) {
			out = append(out, i)
		}
	}
	return out
}

// AddRecording indexes all non-redacted login, cookie, and tenant headers of a
// single recorded mock.
func (idx *LoginWallIndex) AddRecording(host string, reqTime time.Time, headers map[string]string, isRedacted func(lowerHeader, rawVal string) bool) {
	if idx == nil || len(headers) == 0 {
		return
	}
	normHost := NormalizeLoginWallHost(host)
	winIdxs := idx.matchingWindowIndices(reqTime)
	for k, rawVal := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !IsLoginWallHeader(lk) {
			continue
		}
		tv := strings.TrimSpace(rawVal)
		if tv == "" {
			continue
		}
		if isRedacted != nil && isRedacted(lk, tv) {
			continue
		}
		normVal := NormalizeLoginWallValue(lk, tv)
		if normVal == "" {
			continue
		}
		idx.recordValue(normHost, lk, normVal, reqTime, winIdxs)
	}
}

// AddRecordingMulti indexes multi-valued headers (e.g. HTTP/1.1 http.Header)
// of a single recorded mock.
func (idx *LoginWallIndex) AddRecordingMulti(host string, reqTime time.Time, headers map[string][]string, isRedacted func(lowerHeader, rawVal string) bool) {
	if idx == nil || len(headers) == 0 {
		return
	}
	flat := make(map[string]string, len(headers))
	for k, vs := range headers {
		if len(vs) == 0 {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if !IsLoginWallHeader(lk) {
			continue
		}
		if lk == "cookie" {
			flat[lk] = strings.Join(vs, "; ")
		} else {
			flat[lk] = vs[0]
		}
	}
	if len(flat) > 0 {
		idx.AddRecording(host, reqTime, flat, isRedacted)
	}
}

func (idx *LoginWallIndex) recordValue(normHost, lowerHeader, normVal string, reqTime time.Time, winIdxs []int) {
	sk := loginWallScopeKey{host: normHost, header: lowerHeader}
	bucket := idx.byScope[sk]
	if bucket == nil {
		bucket = make(map[[32]byte]*loginWallValueStats, 4)
		idx.byScope[sk] = bucket
	}
	h := sha256.Sum256([]byte(normVal))
	st := bucket[h]
	if st == nil {
		st = &loginWallValueStats{}
		bucket[h] = st
	}
	if !reqTime.IsZero() {
		if st.minReqTime.IsZero() || reqTime.Before(st.minReqTime) {
			st.minReqTime = reqTime
		}
		if st.maxReqTime.IsZero() || reqTime.After(st.maxReqTime) {
			st.maxReqTime = reqTime
		}
	}
	if len(winIdxs) == 0 {
		st.outsideTest = true
		return
	}
	if st.windowIndices == nil {
		st.windowIndices = make(map[int]struct{}, len(winIdxs))
	}
	for _, wi := range winIdxs {
		st.windowIndices[wi] = struct{}{}
	}
}

// Finalize precomputes window overlap adjacency from sched so subsequent
// lookups are lock-free and O(1).
func (idx *LoginWallIndex) Finalize() {
	if idx == nil || idx.finalized {
		return
	}
	idx.finalized = true
	if idx.sched == nil || idx.sched.Len() <= 1 {
		return
	}
	n := idx.sched.Len()
	idx.windowOverlaps = make([][]int, n)
	for i := 0; i < n; i++ {
		wi := idx.sched.Window(i)
		if wi.Start.IsZero() || wi.End.IsZero() {
			continue
		}
		for j := i + 1; j < n; j++ {
			wj := idx.sched.Window(j)
			if wj.Start.IsZero() {
				continue
			}
			// sched is sorted by Start: once wj.Start > wi.End, no later
			// window can overlap wi.
			if wj.Start.After(wi.End) {
				break
			}
			idx.windowOverlaps[i] = append(idx.windowOverlaps[i], j)
			idx.windowOverlaps[j] = append(idx.windowOverlaps[j], i)
		}
	}
}

func (idx *LoginWallIndex) lookupStats(normHost, lowerHeader string, h [32]byte) *loginWallValueStats {
	if idx == nil || len(idx.byScope) == 0 {
		return nil
	}
	if bucket := idx.byScope[loginWallScopeKey{host: normHost, header: lowerHeader}]; len(bucket) > 0 {
		if st, ok := bucket[h]; ok {
			return st
		}
	}
	if normHost != "" {
		if bucket := idx.byScope[loginWallScopeKey{host: "", header: lowerHeader}]; len(bucket) > 0 {
			if st, ok := bucket[h]; ok {
				return st
			}
		}
	}
	return nil
}

// HasValue reports whether normVal appears word-for-word under (host,
// lowerHeader) in idx.
func (idx *LoginWallIndex) HasValue(host, lowerHeader, normVal string) bool {
	if idx == nil || normVal == "" {
		return false
	}
	normHost := NormalizeLoginWallHost(host)
	return idx.lookupStats(normHost, lowerHeader, sha256.Sum256([]byte(normVal))) != nil
}

// MatchingLiveHeaders returns the sorted non-noise login/cookie/tenant header
// names in liveLower whose normalized values appear word-for-word in idx under
// host. Returns nil when none match (fresh per-run token, masked login, or
// renamed tenant), enabling callers to skip candidate filtering in O(1).
func (idx *LoginWallIndex) MatchingLiveHeaders(host string, liveLower map[string]string, isNoise func(lowerHeader string) bool) []string {
	if idx == nil || len(idx.byScope) == 0 || len(liveLower) == 0 {
		return nil
	}
	normHost := NormalizeLoginWallHost(host)
	var matched []string
	for k, rawVal := range liveLower {
		if !IsLoginWallHeader(k) {
			continue
		}
		if isNoise != nil && isNoise(k) {
			continue
		}
		normVal := NormalizeLoginWallValue(k, rawVal)
		if normVal == "" {
			continue
		}
		if idx.lookupStats(normHost, k, sha256.Sum256([]byte(normVal))) != nil {
			matched = append(matched, k)
		}
	}
	if len(matched) > 1 {
		sort.Strings(matched)
	}
	return matched
}

// strictlySequential reports whether value hashes hA and hB under (normHost,
// lowerHeader) represent a clean sequential token renewal: each value appears
// in at least 3 distinct recorded test windows and all recorded calls of one
// value precede all recorded calls of the other with zero interleaving.
func (idx *LoginWallIndex) strictlySequential(normHost, lowerHeader string, hA, hB [32]byte) bool {
	stA := idx.lookupStats(normHost, lowerHeader, hA)
	stB := idx.lookupStats(normHost, lowerHeader, hB)
	if stA == nil || stB == nil {
		return false
	}
	if len(stA.windowIndices) < minSequentialRenewalTests || len(stB.windowIndices) < minSequentialRenewalTests {
		return false
	}
	if stA.minReqTime.IsZero() || stA.maxReqTime.IsZero() || stB.minReqTime.IsZero() || stB.maxReqTime.IsZero() {
		return false
	}
	return stA.maxReqTime.Before(stB.minReqTime) || stB.maxReqTime.Before(stA.minReqTime)
}

func (idx *LoginWallIndex) liveInOpenOrOverlappingWindow(openIdx int, liveStats *loginWallValueStats) bool {
	if idx == nil || liveStats == nil || openIdx < 0 {
		return false
	}
	if _, ok := liveStats.windowIndices[openIdx]; ok {
		return true
	}
	if openIdx < len(idx.windowOverlaps) {
		for _, peer := range idx.windowOverlaps[openIdx] {
			if _, ok := liveStats.windowIndices[peer]; ok {
				return true
			}
		}
	}
	return false
}

// LoginWallQuery carries the per-candidate inputs to LoginWallIndex.Evaluate.
type LoginWallQuery struct {
	Host                  string
	OpenTest              string
	OwnedByOpenTest       bool
	LiveLower             map[string]string
	RecLower              map[string]string
	MatchedKeys           []string
	IsNoise               func(lowerHeader string) bool
	IsMaskedOrSameUser    func(lowerHeader, recRaw, liveRaw string) bool
	LiveInOpenTestInbound func(rawVal, normVal string) bool
}

// Evaluate decides whether a candidate recording carrying q.RecLower must be
// refused for q.LiveLower under the shared login wall.
//
// Rules:
//  1. Unseen live values (fresh per-run tokens, renamed tenants) never refuse.
//  2. Masked logins and same-user refreshed identities (JWT/SigV4/Basic/HMAC)
//     never refuse.
//  3. Tenant headers whose live value stands in the set under this host always
//     refuse a candidate carrying a different tenant.
//  4. Non-owned recordings (another test's or outside-test) always refuse when
//     live stands in the set under this host and the candidate carries another
//     login.
//  5. An open test's own recording carrying another login is refused only if:
//     - the live login stands in the open test's own inbound request, OR
//     - all three hold: (a) the open test overlaps other recorded tests, (b) a
//     recording with the live login lies in the open test's window or an
//     overlapping test's window, and (c) the live and recorded values are not
//     strictly sequential (>= 3 distinct tests each, non-interleaving).
//     Otherwise the own recording stays eligible (with one header-name notice).
func (idx *LoginWallIndex) Evaluate(q LoginWallQuery) (refused bool, refusedHeaders []string) {
	if idx == nil || len(q.LiveLower) == 0 || len(q.RecLower) == 0 {
		return false, nil
	}
	keys := q.MatchedKeys
	if keys == nil {
		keys = idx.MatchingLiveHeaders(q.Host, q.LiveLower, q.IsNoise)
	}
	if len(keys) == 0 {
		return false, nil
	}
	normHost := NormalizeLoginWallHost(q.Host)
	openIdx := -1
	if q.OwnedByOpenTest && q.OpenTest != "" && idx.sched != nil {
		if wi, ok := idx.sched.IndexOfTest(q.OpenTest); ok {
			openIdx = wi
		}
	}
	openHasOverlap := openIdx >= 0 && openIdx < len(idx.windowOverlaps) && len(idx.windowOverlaps[openIdx]) > 0

	for _, k := range keys {
		if q.IsNoise != nil && q.IsNoise(k) {
			continue
		}
		recRaw, ok := q.RecLower[k]
		if !ok {
			continue
		}
		liveRaw := q.LiveLower[k]
		liveNorm := NormalizeLoginWallValue(k, liveRaw)
		recNorm := NormalizeLoginWallValue(k, recRaw)
		if liveNorm == "" || recNorm == "" || liveNorm == recNorm {
			continue
		}
		if q.IsMaskedOrSameUser != nil && q.IsMaskedOrSameUser(k, recRaw, liveRaw) {
			continue
		}

		// Tenant headers with live present in the set stay a hard wall.
		if IsTenantWallHeader(k) {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Never answer with another test's (or unowned) recording carrying
		// a different login when live stands in the set.
		if !q.OwnedByOpenTest {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Open test's own recording: refuse if live login was passed through
		// from the open test's own inbound request.
		if q.LiveInOpenTestInbound != nil && q.LiveInOpenTestInbound(strings.TrimSpace(liveRaw), liveNorm) {
			refusedHeaders = append(refusedHeaders, k)
			continue
		}

		// Open test's own recording: refuse only if (a) open test overlaps
		// others, (b) live login appears in open or overlapping window, and
		// (c) live & recorded values are not strictly sequential (>= 3 tests).
		if openHasOverlap {
			liveHash := sha256.Sum256([]byte(liveNorm))
			liveStats := idx.lookupStats(normHost, k, liveHash)
			if idx.liveInOpenOrOverlappingWindow(openIdx, liveStats) {
				recHash := sha256.Sum256([]byte(recNorm))
				if !idx.strictlySequential(normHost, k, liveHash, recHash) {
					refusedHeaders = append(refusedHeaders, k)
					continue
				}
			}
		}
	}
	if len(refusedHeaders) == 0 {
		return false, nil
	}
	return true, refusedHeaders
}

// FormatLoginWallRefusalReason returns a secret-safe refusal message naming
// only the header names that triggered the login wall (never their values).
func FormatLoginWallRefusalReason(headers []string) string {
	if len(headers) == 0 {
		return "recording refused: login header differs"
	}
	seen := make(map[string]struct{}, len(headers))
	uniq := make([]string, 0, len(headers))
	for _, h := range headers {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		uniq = append(uniq, h)
	}
	if len(uniq) == 0 {
		return "recording refused: login header differs"
	}
	sort.Strings(uniq)
	return "recording refused: login header " + strings.Join(uniq, ", ") + " differs"
}
