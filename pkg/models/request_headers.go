package models

import (
	"mime"
	"sort"
	"strings"
	"sync"
)

// RequestMeaningHeaders is the short, closed list of request headers
// (lowercased) that say WHAT is asked for and therefore stay compared by
// value under strict matching across HTTP/1.1, HTTP/2, and gRPC metadata.
//
// Any other header's changed value (or a changed host/port) alone never
// refuses a call: headers only rank candidates (open test first, equal values
// first, paired login token as preference not a wall, then recorded order),
// and the report names each changed header at most once per set (name only,
// never its value).
var RequestMeaningHeaders = []string{
	"x-amz-target",
	"soapaction",
	"x-http-method-override",
	"range",
	"content-range",
	"x-amz-copy-source",
	"content-type",
}

var requestMeaningHeaderSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(RequestMeaningHeaders))
	for _, h := range RequestMeaningHeaders {
		m[h] = struct{}{}
	}
	return m
}()

// IsRequestMeaningHeader reports whether name (case-insensitive, trimmed) is
// one of the shared RequestMeaningHeaders whose value is compared as part of
// the request.
func IsRequestMeaningHeader(name string) bool {
	_, ok := requestMeaningHeaderSet[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// ContentTypeMediaType returns the lowercased media type of a Content-Type
// header value without parameters (such as charset or multipart boundary).
// When mime.ParseMediaType rejects a malformed value, it falls back to the
// lowercased trimmed prefix before ';'.
func ContentTypeMediaType(value string) string {
	v := strings.TrimSpace(value)
	if v == "" {
		return ""
	}
	if mt, _, err := mime.ParseMediaType(v); err == nil {
		return strings.ToLower(strings.TrimSpace(mt))
	}
	if semi := strings.IndexByte(v, ';'); semi >= 0 {
		v = v[:semi]
	}
	return strings.ToLower(strings.TrimSpace(v))
}

// RequestMeaningHeaderEqual reports whether recorded and live match for a
// header under the shared request-meaning header rule:
//   - for Content-Type: equal media type (parameters ignored);
//   - for the other RequestMeaningHeaders: equal trimmed values;
//   - for any header outside RequestMeaningHeaders: always true (changed value
//     alone never refuses).
func RequestMeaningHeaderEqual(name, recorded, live string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if _, ok := requestMeaningHeaderSet[n]; !ok {
		return true
	}
	if n == "content-type" {
		if recorded == live {
			return true
		}
		return ContentTypeMediaType(recorded) == ContentTypeMediaType(live)
	}
	return strings.TrimSpace(recorded) == strings.TrimSpace(live)
}

// RequestLoginHeaders is the shared list of authentication/login header names
// (lowercased) that participate in set-scoped live<->recorded preference
// pairing during header ranking. Pairing is strictly a preference, never a
// refusal wall.
var RequestLoginHeaders = []string{
	"authorization",
	"proxy-authorization",
	"x-api-key",
	"api-key",
	"x-auth-token",
	"x-vault-token",
	"x-consul-token",
	"private-token",
	"x-gitlab-token",
	"x-goog-api-key",
	"x-amz-security-token",
	"x-access-token",
	"ocp-apim-subscription-key",
	"apikey",
	"x-shopify-access-token",
}

var requestLoginHeaderSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(RequestLoginHeaders))
	for _, h := range RequestLoginHeaders {
		m[h] = struct{}{}
	}
	return m
}()

// IsRequestLoginHeader reports whether name (case-insensitive, trimmed) is on
// the shared RequestLoginHeaders preference-pairing list.
func IsRequestLoginHeader(name string) bool {
	_, ok := requestLoginHeaderSet[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

const maxTrackedChangedHeaders = 4096

// HeaderChangedNoticeTracker records which changed non-meaning header names
// (including host/:authority) have already been reported in the current test
// set so each header name is reported at most once per set. It stores names
// only, never header values.
type HeaderChangedNoticeTracker struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

// NewHeaderChangedNoticeTracker returns an empty set-scoped tracker.
func NewHeaderChangedNoticeTracker() *HeaderChangedNoticeTracker {
	return &HeaderChangedNoticeTracker{
		seen: make(map[string]struct{}),
	}
}

// Reset clears all tracked header names (called when a new test set is staged).
func (t *HeaderChangedNoticeTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen = make(map[string]struct{})
}

// Claim marks headerName (lowercased, trimmed) as reported for this set and
// returns true iff it had not yet been reported. Never accepts or stores values.
func (t *HeaderChangedNoticeTracker) Claim(headerName string) bool {
	if t == nil {
		return false
	}
	n := strings.ToLower(strings.TrimSpace(headerName))
	if n == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.seen[n]; ok {
		return false
	}
	if len(t.seen) >= maxTrackedChangedHeaders {
		return false
	}
	t.seen[n] = struct{}{}
	return true
}

// ClaimAll marks each name in headerNames and returns the sorted, deduplicated
// subset of names that were newly claimed in this call.
func (t *HeaderChangedNoticeTracker) ClaimAll(headerNames []string) []string {
	if t == nil || len(headerNames) == 0 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var claimed []string
	for _, raw := range headerNames {
		n := strings.ToLower(strings.TrimSpace(raw))
		if n == "" {
			continue
		}
		if _, ok := t.seen[n]; ok {
			continue
		}
		if len(t.seen) >= maxTrackedChangedHeaders {
			break
		}
		t.seen[n] = struct{}{}
		claimed = append(claimed, n)
	}
	if len(claimed) > 1 {
		sort.Strings(claimed)
	}
	return claimed
}

// HeaderLoginDiff describes one login header on a candidate whose live value
// differs from (or matches, when in LoginExact) the recorded value. Raw values
// remain in memory only and are never logged.
type HeaderLoginDiff struct {
	Header   string // lowercased header name
	Recorded string
	Live     string
}

// HeaderRankCandidate summarizes the header comparison of one candidate
// recording for RankHeaderCandidates. Candidates are passed in recorded order.
type HeaderRankCandidate struct {
	// OwnedByOpenTest is true when the candidate belongs to the currently open
	// test. Open-test recordings always rank ahead of background/other
	// recordings regardless of header values.
	OwnedByOpenTest bool
	// HostChanged is true when the request host/port (or :authority) differs
	// from the recording.
	HostChanged bool
	// ChangedValueCount is the number of non-meaning, non-login headers whose
	// value differs between the recording and the live request.
	// Callers must NOT count trace/observability headers (e.g. traceparent,
	// tracestate, x-b3-*, newrelic, sw8, uber-trace-id, x-request-id,
	// elastic-apm-traceparent), hop-by-hop headers (connection, keep-alive,
	// proxy-connection, transfer-encoding, te, trailer, upgrade), or
	// content-length here — otherwise a sampling flag flipping 0/1 by chance
	// would reorder a polling test.
	ChangedValueCount int
	// LoginDiffs lists login headers (IsRequestLoginHeader) present on both
	// sides whose value changed.
	LoginDiffs []HeaderLoginDiff
	// LoginExact lists login headers present on both sides whose value matched
	// identically.
	LoginExact []HeaderLoginDiff
}

type headerPairKey struct {
	scope  string
	header string
}

type headerBindingRecord struct {
	key      headerPairKey
	live     string
	recorded string
	addedL   bool
	addedR   bool
}

const maxHeaderPreferenceBindings = 4096

// HeaderPreferencePairs maintains set-scoped live<->recorded login-token
// preferences for RankHeaderCandidates. A pair is strictly a ranking
// preference, never a wall: when every recording under the paired token is
// exhausted, remaining candidates continue in recorded order.
type HeaderPreferencePairs struct {
	mu                   sync.Mutex
	liveToRec            map[headerPairKey]map[string]string
	recToLive            map[headerPairKey]map[string]string
	total                int
	outsideNoticeEmitted bool
	notices              *HeaderChangedNoticeTracker
	customNotices        map[string]bool
}

// NewHeaderPreferencePairs returns an empty set-scoped preference table.
func NewHeaderPreferencePairs() *HeaderPreferencePairs {
	return &HeaderPreferencePairs{
		liveToRec: make(map[headerPairKey]map[string]string),
		recToLive: make(map[headerPairKey]map[string]string),
		notices:   NewHeaderChangedNoticeTracker(),
	}
}

// Reset clears all pairings and notices (called when a new test set is staged).
func (p *HeaderPreferencePairs) Reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.liveToRec = make(map[headerPairKey]map[string]string)
	p.recToLive = make(map[headerPairKey]map[string]string)
	p.total = 0
	p.outsideNoticeEmitted = false
	p.customNotices = nil
	if p.notices != nil {
		p.notices.Reset()
	}
}

// EmitNoticeOnce returns true at most once per unique key for this set's
// HeaderPreferencePairs instance (cleared on Reset and dropped automatically
// when a new set replaces the HeaderPreferencePairs instance).
func (p *HeaderPreferencePairs) EmitNoticeOnce(key string) bool {
	if p == nil || key == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.customNotices == nil {
		p.customNotices = make(map[string]bool, 4)
	}
	if p.customNotices[key] {
		return false
	}
	if len(p.customNotices) >= 256 {
		return false
	}
	p.customNotices[key] = true
	return true
}

// ChangedNotices returns the set-scoped changed-header notice tracker paired
// with p (or nil when p is nil).
func (p *HeaderPreferencePairs) ChangedNotices() *HeaderChangedNoticeTracker {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.notices == nil {
		p.notices = NewHeaderChangedNoticeTracker()
	}
	t := p.notices
	p.mu.Unlock()
	return t
}

// EmitOutsideTestNoticeOnce marks the set's one-time outside-of-test Info
// notice as emitted and returns true on the first call only.
func (p *HeaderPreferencePairs) EmitOutsideTestNoticeOnce() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.outsideNoticeEmitted {
		return false
	}
	p.outsideNoticeEmitted = true
	return true
}

// IsRecordedTakenByOther reports whether recorded is already paired with a
// different live token, or live is already paired with a different recorded
// token, under (scope, header).
func (p *HeaderPreferencePairs) IsRecordedTakenByOther(scope, header, recorded, live string) bool {
	if p == nil || recorded == "" || live == "" {
		return false
	}
	k := headerPairKey{
		scope:  strings.ToLower(strings.TrimSpace(scope)),
		header: strings.ToLower(strings.TrimSpace(header)),
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if owner, ok := p.recToLive[k][recorded]; ok && owner != live {
		return true
	}
	if boundRec, ok := p.liveToRec[k][live]; ok && boundRec != recorded {
		return true
	}
	return false
}

// AllPaired reports whether every diff in diffs matches an already-established
// live -> recorded preference pair under scope.
func (p *HeaderPreferencePairs) AllPaired(scope string, diffs []HeaderLoginDiff) bool {
	if p == nil || len(diffs) == 0 {
		return false
	}
	normScope := strings.ToLower(strings.TrimSpace(scope))
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.allPairedLocked(normScope, diffs)
}

// RecordExact reserves exact login-header values (recorded == live) so another
// live user with a renewed token prefers a free recorded value first, returning
// a rollback closure for failed claims.
func (p *HeaderPreferencePairs) RecordExact(scope string, exact []HeaderLoginDiff) func() {
	if p == nil || len(exact) == 0 {
		return nil
	}
	return p.recordExact(strings.ToLower(strings.TrimSpace(scope)), exact)
}

// RankHeaderCandidates orders all candidate indices according to the shared
// header-ranking rule (never dropping any candidate):
//  1. Recordings of the open test (OwnedByOpenTest == true) always come before
//     non-open-test recordings.
//  2. Within each bucket:
//     a. Equal header values & host first (in recorded order).
//     b. Paired login-token preference next (or binding a free recorded token
//     when no exact or already-paired candidate exists in the active bucket).
//     c. Remaining candidates next (fewer changed non-login header values /
//     same host first, breaking ties in recorded order).
//
// When a new login-token preference is recorded for the winning bucket,
// rollback undoes it if the caller fails to consume the selected candidate.
func (p *HeaderPreferencePairs) RankHeaderCandidates(scope string, cands []HeaderRankCandidate) (order []int, rollback func()) {
	normScope := strings.ToLower(strings.TrimSpace(scope))
	n := len(cands)
	if n == 0 {
		return nil, nil
	}
	var ownIdxs, otherIdxs []int
	for i := range cands {
		if cands[i].OwnedByOpenTest {
			ownIdxs = append(ownIdxs, i)
		} else {
			otherIdxs = append(otherIdxs, i)
		}
	}

	var rb func()
	if len(ownIdxs) > 0 {
		rankedOwn, ownRB := p.rankBucket(normScope, cands, ownIdxs, true)
		rb = ownRB
		if len(otherIdxs) == 0 {
			return rankedOwn, rb
		}
		rankedOther, _ := p.rankBucket(normScope, cands, otherIdxs, false)
		return append(rankedOwn, rankedOther...), rb
	}
	return p.rankBucket(normScope, cands, otherIdxs, true)
}

// RankHeaderCandidatesWithUnserved extends RankHeaderCandidates for stateful
// cursor pools where some candidates have already been served: unserved
// candidates are ranked first (exact -> equal login -> paired -> free -> rest),
// followed by already-served candidates. When every candidate is already
// served, all candidates are returned in recorded order with walkAll=true so
// cursor walks saturate on the last recording as in the released version.
func (p *HeaderPreferencePairs) RankHeaderCandidatesWithUnserved(scope string, cands []HeaderRankCandidate, unserved []bool) (order []int, rollback func(), walkAll bool) {
	if len(cands) == 0 {
		return nil, nil, false
	}
	if len(unserved) != len(cands) {
		ord, rb := p.RankHeaderCandidates(scope, cands)
		return ord, rb, false
	}
	var unservedIdxs, servedIdxs []int
	for i, u := range unserved {
		if u {
			unservedIdxs = append(unservedIdxs, i)
		} else {
			servedIdxs = append(servedIdxs, i)
		}
	}
	if len(unservedIdxs) == 0 {
		all := make([]int, len(cands))
		for i := range all {
			all[i] = i
		}
		return all, nil, true
	}
	if len(servedIdxs) == 0 {
		ord, rb := p.RankHeaderCandidates(scope, cands)
		return ord, rb, false
	}
	sub := make([]HeaderRankCandidate, len(unservedIdxs))
	for i, idx := range unservedIdxs {
		sub[i] = cands[idx]
	}
	subOrd, rb := p.RankHeaderCandidates(scope, sub)
	if rb == nil && p != nil && len(subOrd) > 0 && len(sub[subOrd[0]].LoginDiffs) > 0 {
		rb = p.claimFreeRecordedForExhaustedLive(strings.ToLower(strings.TrimSpace(scope)), sub[subOrd[0]].LoginDiffs)
	}
	out := make([]int, 0, len(cands))
	for _, pos := range subOrd {
		out = append(out, unservedIdxs[pos])
	}
	out = append(out, servedIdxs...)
	return out, rb, false
}

// claimFreeRecordedForExhaustedLive claims an unserved recorded token for an
// already-paired live token whose earlier paired recording was consumed, only
// when no other live token owns that recorded value; returns a rollback func.
func (p *HeaderPreferencePairs) claimFreeRecordedForExhaustedLive(scope string, diffs []HeaderLoginDiff) func() {
	if p == nil || len(diffs) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var added []headerBindingRecord
	for _, d := range diffs {
		if d.Header == "" || d.Recorded == "" || d.Live == "" {
			continue
		}
		if p.total >= maxHeaderPreferenceBindings {
			break
		}
		k := headerPairKey{scope: scope, header: strings.ToLower(strings.TrimSpace(d.Header))}
		if owner, taken := p.recToLive[k][d.Recorded]; taken && owner != d.Live {
			continue
		}
		if p.recToLive[k] == nil {
			p.recToLive[k] = make(map[string]string)
		}
		if _, exists := p.recToLive[k][d.Recorded]; !exists {
			p.recToLive[k][d.Recorded] = d.Live
			p.total++
			added = append(added, headerBindingRecord{key: k, live: d.Live, recorded: d.Recorded, addedR: true})
		}
	}
	return p.makeRollback(added)
}

func (p *HeaderPreferencePairs) rankBucket(scope string, cands []HeaderRankCandidate, idxs []int, allowBind bool) ([]int, func()) {
	if len(idxs) == 0 {
		return nil, nil
	}
	// Same host ALWAYS comes first, everywhere (before login-token or other
	// header ranking on another host).
	var sameHostIdxs, otherHostIdxs []int
	for _, i := range idxs {
		if !cands[i].HostChanged {
			sameHostIdxs = append(sameHostIdxs, i)
		} else {
			otherHostIdxs = append(otherHostIdxs, i)
		}
	}
	if len(sameHostIdxs) > 0 && len(otherHostIdxs) > 0 {
		rankedSame, rb := p.rankHostBucket(scope, cands, sameHostIdxs, allowBind)
		rankedOther, _ := p.rankHostBucket(scope, cands, otherHostIdxs, false)
		return append(rankedSame, rankedOther...), rb
	}
	return p.rankHostBucket(scope, cands, idxs, allowBind)
}

func (p *HeaderPreferencePairs) rankHostBucket(scope string, cands []HeaderRankCandidate, idxs []int, allowBind bool) ([]int, func()) {
	if len(idxs) == 0 {
		return nil, nil
	}

	// Detect whether any candidate in this bucket shares a login header with
	// the live call. When true, a candidate without that login header
	// (len(LoginExact)==0 && len(LoginDiffs)==0) stays behind Tier 2 (paired)
	// rather than being treated as an exact match.
	bucketHasLogin := false
	for _, i := range idxs {
		if len(cands[i].LoginExact) > 0 || len(cands[i].LoginDiffs) > 0 {
			bucketHasLogin = true
			break
		}
	}

	// Sort a slice stably by (HostChanged, ChangedValueCount) preserving
	// recorded order on ties, with an O(N) fast check so already-ordered
	// pools (e.g. 2,000 identical polling candidates) skip sort.SliceStable.
	stableHeaderOrder := func(list []int) {
		if len(list) <= 1 {
			return
		}
		sorted := true
		for k := 1; k < len(list); k++ {
			ca, cb := cands[list[k-1]], cands[list[k]]
			if (ca.HostChanged && !cb.HostChanged) || (ca.HostChanged == cb.HostChanged && ca.ChangedValueCount > cb.ChangedValueCount) {
				sorted = false
				break
			}
		}
		if sorted {
			return
		}
		sort.SliceStable(list, func(a, b int) bool {
			ca, cb := cands[list[a]], cands[list[b]]
			if ca.HostChanged != cb.HostChanged {
				return !ca.HostChanged
			}
			return ca.ChangedValueCount < cb.ChangedValueCount
		})
	}

	// Tier 0: all equal (equal host, zero non-login diffs, zero login diffs;
	// and when the bucket has login headers, at least one equal login header).
	// Tier 1: equal login on every shared login header (LoginExact non-empty,
	// LoginDiffs empty), even when another header or host changed.
	var exact []int
	var loginEqual []int
	var remaining []int
	for _, i := range idxs {
		c := cands[i]
		if len(c.LoginDiffs) == 0 && (!bucketHasLogin || len(c.LoginExact) > 0) {
			if !c.HostChanged && c.ChangedValueCount == 0 {
				exact = append(exact, i)
			} else {
				loginEqual = append(loginEqual, i)
			}
		} else {
			remaining = append(remaining, i)
		}
	}

	if len(exact) > 0 {
		var rb func()
		if allowBind && p != nil && len(cands[exact[0]].LoginExact) > 0 {
			rb = p.recordExact(scope, cands[exact[0]].LoginExact)
		}
		stableHeaderOrder(loginEqual)
		stableHeaderOrder(remaining)
		out := make([]int, 0, len(idxs))
		out = append(out, exact...)
		out = append(out, loginEqual...)
		out = append(out, remaining...)
		return out, rb
	}

	if len(loginEqual) > 0 {
		stableHeaderOrder(loginEqual)
		var rb func()
		if allowBind && p != nil && len(cands[loginEqual[0]].LoginExact) > 0 {
			rb = p.recordExact(scope, cands[loginEqual[0]].LoginExact)
		}
		stableHeaderOrder(remaining)
		out := make([]int, 0, len(idxs))
		out = append(out, loginEqual...)
		out = append(out, remaining...)
		return out, rb
	}

	if p == nil {
		stableHeaderOrder(remaining)
		return remaining, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// Tier 2: candidates whose login diffs match an existing preference pair.
	// Candidates without a login header (when bucketHasLogin) remain in rest
	// behind Tier 2.
	var paired []int
	var rest []int
	for _, i := range remaining {
		if len(cands[i].LoginDiffs) > 0 && p.allPairedLocked(scope, cands[i].LoginDiffs) {
			paired = append(paired, i)
		} else {
			rest = append(rest, i)
		}
	}
	if len(paired) > 0 {
		stableHeaderOrder(paired)
		stableHeaderOrder(rest)
		out := make([]int, 0, len(idxs))
		out = append(out, paired...)
		out = append(out, rest...)
		return out, nil
	}

	// Tier 3: bind the first bijectively free recorded login value as a
	// preference (only when no candidate had an equal or paired login token),
	// keeping every other candidate behind it in order (never a wall).
	if allowBind {
		stableHeaderOrder(remaining)
		for pos, i := range remaining {
			diffs := cands[i].LoginDiffs
			if len(diffs) == 0 || !p.allBijectivelyFreeLocked(scope, diffs) {
				continue
			}
			added := p.bindLocked(scope, diffs)
			var chosen []int
			var tail []int
			chosen = append(chosen, i)
			for jPos, j := range remaining {
				if jPos == pos {
					continue
				}
				if sameHeaderLoginDiffs(cands[j].LoginDiffs, diffs) {
					chosen = append(chosen, j)
				} else {
					tail = append(tail, j)
				}
			}
			out := make([]int, 0, len(idxs))
			out = append(out, chosen...)
			out = append(out, tail...)
			return out, p.makeRollback(added)
		}
	}

	// Tier 4: no exact, equal-login, paired, or free login token — recorded
	// order (with fewer non-login header / host diffs preferred stably).
	stableHeaderOrder(remaining)
	return remaining, nil
}

func (p *HeaderPreferencePairs) recordExact(scope string, exact []HeaderLoginDiff) func() {
	if p == nil || len(exact) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var added []headerBindingRecord
	for _, d := range exact {
		if d.Header == "" || d.Live == "" || d.Recorded == "" {
			continue
		}
		if p.total >= maxHeaderPreferenceBindings {
			break
		}
		k := headerPairKey{scope: scope, header: strings.ToLower(strings.TrimSpace(d.Header))}
		if _, takenL := p.liveToRec[k][d.Live]; takenL {
			continue
		}
		if _, takenR := p.recToLive[k][d.Recorded]; takenR {
			continue
		}
		if p.liveToRec[k] == nil {
			p.liveToRec[k] = make(map[string]string)
		}
		if p.recToLive[k] == nil {
			p.recToLive[k] = make(map[string]string)
		}
		p.liveToRec[k][d.Live] = d.Recorded
		p.recToLive[k][d.Recorded] = d.Live
		p.total++
		added = append(added, headerBindingRecord{
			key:      k,
			live:     d.Live,
			recorded: d.Recorded,
			addedL:   true,
			addedR:   true,
		})
	}
	return p.makeRollback(added)
}

func (p *HeaderPreferencePairs) allPairedLocked(scope string, diffs []HeaderLoginDiff) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		k := headerPairKey{scope: scope, header: strings.ToLower(strings.TrimSpace(d.Header))}
		rec, ok := p.liveToRec[k][d.Live]
		if !ok || rec != d.Recorded {
			return false
		}
	}
	return true
}

func (p *HeaderPreferencePairs) allBijectivelyFreeLocked(scope string, diffs []HeaderLoginDiff) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		k := headerPairKey{scope: scope, header: strings.ToLower(strings.TrimSpace(d.Header))}
		if rec, ok := p.liveToRec[k][d.Live]; ok && rec != d.Recorded {
			return false
		}
		if live, ok := p.recToLive[k][d.Recorded]; ok && live != d.Live {
			return false
		}
	}
	return true
}

func (p *HeaderPreferencePairs) bindLocked(scope string, diffs []HeaderLoginDiff) []headerBindingRecord {
	var added []headerBindingRecord
	for _, d := range diffs {
		if d.Header == "" || d.Live == "" || d.Recorded == "" {
			continue
		}
		if p.total >= maxHeaderPreferenceBindings {
			break
		}
		k := headerPairKey{scope: scope, header: strings.ToLower(strings.TrimSpace(d.Header))}
		if p.liveToRec[k] == nil {
			p.liveToRec[k] = make(map[string]string)
		}
		if p.recToLive[k] == nil {
			p.recToLive[k] = make(map[string]string)
		}
		rec := headerBindingRecord{key: k, live: d.Live, recorded: d.Recorded}
		if _, ok := p.liveToRec[k][d.Live]; !ok {
			p.liveToRec[k][d.Live] = d.Recorded
			rec.addedL = true
		}
		if _, ok := p.recToLive[k][d.Recorded]; !ok {
			p.recToLive[k][d.Recorded] = d.Live
			rec.addedR = true
		}
		if rec.addedL || rec.addedR {
			p.total++
			added = append(added, rec)
		}
	}
	return added
}

func (p *HeaderPreferencePairs) makeRollback(added []headerBindingRecord) func() {
	if len(added) == 0 {
		return nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			for _, rec := range added {
				if rec.addedL && p.liveToRec[rec.key][rec.live] == rec.recorded {
					delete(p.liveToRec[rec.key], rec.live)
				}
				if rec.addedR && p.recToLive[rec.key][rec.recorded] == rec.live {
					delete(p.recToLive[rec.key], rec.recorded)
				}
				if p.total > 0 {
					p.total--
				}
			}
		})
	}
}

func sameHeaderLoginDiffs(a, b []HeaderLoginDiff) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	if len(a) == 1 {
		return strings.EqualFold(a[0].Header, b[0].Header) && a[0].Recorded == b[0].Recorded && a[0].Live == b[0].Live
	}
	// Compare independent of slice/map iteration order.
	sa := make([]HeaderLoginDiff, len(a))
	sb := make([]HeaderLoginDiff, len(b))
	for i := range a {
		sa[i] = HeaderLoginDiff{Header: strings.ToLower(strings.TrimSpace(a[i].Header)), Recorded: a[i].Recorded, Live: a[i].Live}
		sb[i] = HeaderLoginDiff{Header: strings.ToLower(strings.TrimSpace(b[i].Header)), Recorded: b[i].Recorded, Live: b[i].Live}
	}
	less := func(x, y HeaderLoginDiff) bool {
		if x.Header != y.Header {
			return x.Header < y.Header
		}
		if x.Recorded != y.Recorded {
			return x.Recorded < y.Recorded
		}
		return x.Live < y.Live
	}
	sort.Slice(sa, func(i, j int) bool { return less(sa[i], sa[j]) })
	sort.Slice(sb, func(i, j int) bool { return less(sb[i], sb[j]) })
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}
