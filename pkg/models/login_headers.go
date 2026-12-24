package models

import (
	"strings"
	"sync"
)

// LoginHeaders is the explicit, closed list of request authentication/login
// header names (lowercased) whose changed value alone never causes a strict
// refusal when present on both the recorded and live request. A missing header
// stays a difference (except x-amz-security-token, whose documented presence
// rule in FlakyPresenceExcusedHeaders remains unchanged).
//
// Never match by substring ("contains token"): continuation, page, next, and
// sync tokens (such as x-ms-continuation) decide the answer and are NOT on
// this list.
var LoginHeaders = []string{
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
}

var loginHeaderSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(LoginHeaders))
	for _, h := range LoginHeaders {
		m[h] = struct{}{}
	}
	return m
}()

// IsLoginHeader reports whether name (case-insensitive, trimmed) is on the
// explicit LoginHeaders list.
func IsLoginHeader(name string) bool {
	_, ok := loginHeaderSet[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// LoginHeaderDiff describes one explicit login header (LoginHeaders) present
// on both the recorded and live request whose value changed (or matched when
// passed to RecordExact). Raw values remain in memory only and are never logged.
type LoginHeaderDiff struct {
	Header   string // lowercased header name
	Recorded string
	Live     string
}

// LoginHeaderTier names which ranking tier selected the winning candidates.
type LoginHeaderTier int

const (
	// LoginHeaderTierExact means at least one candidate matched all login
	// headers with the exact recorded value.
	LoginHeaderTierExact LoginHeaderTier = iota
	// LoginHeaderTierPaired means the live value(s) matched an existing
	// set-scoped fixed pair.
	LoginHeaderTierPaired
	// LoginHeaderTierFree means a free recorded value was bound to the live
	// value for the remainder of the set.
	LoginHeaderTierFree
	// LoginHeaderTierFallback means no free recorded value remained, so
	// candidates are returned in recorded order as in v3.13.23.
	LoginHeaderTierFallback
)

type loginPairKey struct {
	scope  string
	header string
}

type loginBindingRecord struct {
	key      loginPairKey
	live     string
	recorded string
	addedL   bool
	updatedL bool
	prevRec  string
	addedR   bool
}

// LoginHeaderPairs maintains set-scoped bijective pairings between live and
// recorded login-header values so two users whose tokens both renewed keep
// their own answers across the whole test set (shared by HTTP/1.1, HTTP/2,
// and gRPC):
//
//   - (a) same value wins;
//   - (b) otherwise a fixed pair: the first live value that takes recorded
//     value A keeps A for the whole set, and a second live value cannot take A
//     as long as another recorded value is free;
//   - (c) nothing left over: recorded order as in v3.13.23, with at most ONE
//     notice per set (header name only, never token values).
type LoginHeaderPairs struct {
	mu                   sync.Mutex
	liveToRec            map[loginPairKey]map[string]string
	recToLive            map[loginPairKey]map[string]string
	noticeEmitted        bool
	outsideNoticeEmitted bool
}

// NewLoginHeaderPairs creates an empty set-scoped login-header pair table.
func NewLoginHeaderPairs() *LoginHeaderPairs {
	return &LoginHeaderPairs{
		liveToRec: make(map[loginPairKey]map[string]string),
		recToLive: make(map[loginPairKey]map[string]string),
	}
}

// Select ranks candidate indices 0..len(diffsByCand)-1 according to rules
// (a), (b), and (c). Use Reserve when the caller may fail to claim and needs
// rollback on an unserved attempt.
func (p *LoginHeaderPairs) Select(scope string, diffsByCand [][]LoginHeaderDiff) ([]int, LoginHeaderTier) {
	indices, tier, _ := p.Reserve(scope, diffsByCand)
	return indices, tier
}

// Reserve ranks candidate indices 0..len(diffsByCand)-1 according to rules
// (a), (b), and (c). scope partitions pairings by destination/authority so
// tokens for different upstreams never collide (empty scope is allowed).
//
// For Tier (b) free bindings, Reserve atomically binds the chosen recorded
// equivalence class under strict bijectivity before returning (so concurrent
// reusable calls with different renewed tokens never both take the same
// recorded value) and returns a rollback function that undoes ONLY the newly
// created bindings if the subsequent claim fails or the walk is exhausted.
//
// When tier == LoginHeaderTierFallback, callers should invoke
// EmitFallbackNoticeOnce() after serving to emit at most one notice per set.
func (p *LoginHeaderPairs) Reserve(scope string, diffsByCand [][]LoginHeaderDiff) ([]int, LoginHeaderTier, func()) {
	if len(diffsByCand) == 0 {
		return nil, LoginHeaderTierExact, nil
	}

	// (a) Same value wins.
	var exact []int
	for i, diffs := range diffsByCand {
		if len(diffs) == 0 {
			exact = append(exact, i)
		}
	}
	if len(exact) > 0 {
		return exact, LoginHeaderTierExact, nil
	}
	if p == nil {
		all := make([]int, len(diffsByCand))
		for i := range diffsByCand {
			all[i] = i
		}
		return all, LoginHeaderTierFallback, nil
	}

	normScope := strings.ToLower(strings.TrimSpace(scope))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.liveToRec == nil {
		p.liveToRec = make(map[loginPairKey]map[string]string)
		p.recToLive = make(map[loginPairKey]map[string]string)
	}

	// (b1) Existing fixed pair: every differing login header already pairs
	// live -> recorded.
	var paired []int
	for i, diffs := range diffsByCand {
		if p.allPairedLocked(normScope, diffs) {
			paired = append(paired, i)
		}
	}
	if len(paired) > 0 {
		return paired, LoginHeaderTierPaired, nil
	}

	// (b2) Strict bijective free recorded value: every differing login header
	// must be either already paired (live -> rec) or BOTH live and recorded
	// unbound. An already-bound live value never steals another user's unbound
	// recorded value into recToLive.
	chosenFree := -1
	for i, diffs := range diffsByCand {
		if p.allBijectivelyFreeLocked(normScope, diffs) {
			chosenFree = i
			break
		}
	}
	if chosenFree >= 0 {
		chosenDiffs := diffsByCand[chosenFree]
		added := p.bindLocked(normScope, chosenDiffs)
		var group []int
		for i, diffs := range diffsByCand {
			if sameLoginDiffs(diffs, chosenDiffs) {
				group = append(group, i)
			}
		}
		return group, LoginHeaderTierFree, p.makeRollback(added)
	}

	// (c) Nothing left over: recorded order as in v3.13.23.
	all := make([]int, len(diffsByCand))
	for i := range diffsByCand {
		all[i] = i
	}
	return all, LoginHeaderTierFallback, nil
}

// ReservePreference ranks candidate indices 0..len(diffsByCand)-1 treating
// login-header pairing as a preference rather than a hard wall:
//   - Prefer unserved exact-value matches, then unserved existing-pair matches,
//     then unserved recorded values not held by another live token (allowing
//     the same live token to advance in recorded order once its paired
//     recordings have been served).
//   - When every recording of the call has already been served or no free
//     recorded value remains, return all candidates in recorded order with
//     walkAll=true so cursor walks saturate on the last recording as in v3.13.23.
//
// When len(unserved) != len(diffsByCand), all candidates are treated as unserved.
func (p *LoginHeaderPairs) ReservePreference(scope string, diffsByCand [][]LoginHeaderDiff, unserved []bool) ([]int, LoginHeaderTier, func(), bool) {
	if len(diffsByCand) == 0 {
		return nil, LoginHeaderTierExact, nil, false
	}
	hasUnservedMask := len(unserved) == len(diffsByCand)
	isUnserved := func(i int) bool {
		return !hasUnservedMask || unserved[i]
	}
	allIndices := func() []int {
		all := make([]int, len(diffsByCand))
		for i := range diffsByCand {
			all[i] = i
		}
		return all
	}
	anyUnserved := false
	for i := range diffsByCand {
		if isUnserved(i) {
			anyUnserved = true
			break
		}
	}

	// (a) Exact-value matches: unserved exact matches win immediately.
	var exactUnserved, exactAll []int
	for i, diffs := range diffsByCand {
		if len(diffs) == 0 {
			exactAll = append(exactAll, i)
			if isUnserved(i) {
				exactUnserved = append(exactUnserved, i)
			}
		}
	}
	if len(exactUnserved) > 0 {
		return exactUnserved, LoginHeaderTierExact, nil, false
	}
	if p == nil {
		if len(exactAll) > 0 && !anyUnserved {
			return allIndices(), LoginHeaderTierExact, nil, true
		}
		if len(exactAll) > 0 {
			return exactAll, LoginHeaderTierExact, nil, false
		}
		return allIndices(), LoginHeaderTierFallback, nil, true
	}

	normScope := strings.ToLower(strings.TrimSpace(scope))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.liveToRec == nil {
		p.liveToRec = make(map[loginPairKey]map[string]string)
		p.recToLive = make(map[loginPairKey]map[string]string)
	}

	// If exact matches exist but all of them were already served, stay on them
	// only when no unserved candidate free of other live tokens remains.
	if len(exactAll) > 0 {
		if !anyUnserved {
			return allIndices(), LoginHeaderTierExact, nil, true
		}
		if !p.hasUnservedNotTakenByOtherLocked(normScope, diffsByCand, isUnserved) {
			return exactAll, LoginHeaderTierExact, nil, false
		}
	}

	// (b1) Existing fixed pair: unserved paired candidates win.
	var pairedUnserved, pairedAll []int
	for i, diffs := range diffsByCand {
		if len(diffs) > 0 && p.allPairedLocked(normScope, diffs) {
			pairedAll = append(pairedAll, i)
			if isUnserved(i) {
				pairedUnserved = append(pairedUnserved, i)
			}
		}
	}
	if len(pairedUnserved) > 0 {
		return pairedUnserved, LoginHeaderTierPaired, nil, false
	}
	if len(pairedAll) > 0 && !anyUnserved {
		return allIndices(), LoginHeaderTierPaired, nil, true
	}

	// (b2) Preference over unserved candidates whose recorded token is not held
	// by a DIFFERENT live token: first prefer strictly bijectively free (live
	// unbound too), then allow an already-paired live token whose paired
	// recordings are exhausted to advance in recorded order.
	chosen := -1
	for i, diffs := range diffsByCand {
		if len(diffs) > 0 && isUnserved(i) && p.allBijectivelyFreeLocked(normScope, diffs) {
			chosen = i
			break
		}
	}
	if chosen < 0 {
		for i, diffs := range diffsByCand {
			if len(diffs) > 0 && isUnserved(i) && p.allFreeOfOtherLiveLocked(normScope, diffs) {
				chosen = i
				break
			}
		}
	}
	if chosen >= 0 {
		chosenDiffs := diffsByCand[chosen]
		added := p.bindAdvanceLocked(normScope, chosenDiffs)
		var group []int
		for i, diffs := range diffsByCand {
			if sameLoginDiffs(diffs, chosenDiffs) {
				group = append(group, i)
			}
		}
		return group, LoginHeaderTierFree, p.makeRollback(added), false
	}

	// (c) Nothing left over: walk all candidates in recorded order (v3.13.23).
	return allIndices(), LoginHeaderTierFallback, nil, true
}

// RecordExact reserves identity pairings (val <-> val) when an exact-value
// match wins (Tier (a)) so a subsequent user whose token renewed cannot claim
// the exact-matched user's recorded value while another recorded value is free.
// Returns a rollback function that undoes newly inserted identity pairings if
// the claim fails.
func (p *LoginHeaderPairs) RecordExact(scope string, exactHeaders []LoginHeaderDiff) func() {
	if p == nil || len(exactHeaders) == 0 {
		return nil
	}
	normScope := strings.ToLower(strings.TrimSpace(scope))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.liveToRec == nil {
		p.liveToRec = make(map[loginPairKey]map[string]string)
		p.recToLive = make(map[loginPairKey]map[string]string)
	}
	var added []loginBindingRecord
	for _, d := range exactHeaders {
		nh := normLoginHeader(d.Header)
		if nh == "" || d.Recorded == "" || d.Recorded != d.Live {
			continue
		}
		k := loginPairKey{scope: normScope, header: nh}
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
		added = append(added, loginBindingRecord{
			key:      k,
			live:     d.Live,
			recorded: d.Recorded,
			addedL:   true,
			addedR:   true,
		})
	}
	return p.makeRollback(added)
}

// IsRecordedTakenByOther reports whether pairing (live -> recorded) conflicts
// with an existing bijective pair under (scope, header): either recorded is
// already paired to a different live token (!= live), or live is already paired
// to a different recorded token (!= recorded). Read-only.
func (p *LoginHeaderPairs) IsRecordedTakenByOther(scope, header, recorded, live string) bool {
	if p == nil || recorded == "" || live == "" || recorded == live {
		return false
	}
	k := loginPairKey{
		scope:  strings.ToLower(strings.TrimSpace(scope)),
		header: normLoginHeader(header),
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

// EmitFallbackNoticeOnce marks the set's one-time fallback notice as emitted
// and returns true on the first call only (false on all subsequent calls in
// this set).
func (p *LoginHeaderPairs) EmitFallbackNoticeOnce() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.noticeEmitted {
		return false
	}
	p.noticeEmitted = true
	return true
}

// EmitOutsideTestNoticeOnce marks the set's one-time outside-of-test Info
// notice as emitted and returns true on the first call only (reset per set on
// MockManager.ResetForReplaySession).
func (p *LoginHeaderPairs) EmitOutsideTestNoticeOnce() bool {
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

func normLoginHeader(header string) string {
	return strings.ToLower(strings.TrimSpace(header))
}

func (p *LoginHeaderPairs) allPairedLocked(scope string, diffs []LoginHeaderDiff) bool {
	for _, d := range diffs {
		nh := normLoginHeader(d.Header)
		if nh == "" || d.Live == "" || d.Recorded == "" {
			return false
		}
		k := loginPairKey{scope: scope, header: nh}
		if rec, ok := p.liveToRec[k][d.Live]; !ok || rec != d.Recorded {
			return false
		}
	}
	return true
}

func (p *LoginHeaderPairs) allBijectivelyFreeLocked(scope string, diffs []LoginHeaderDiff) bool {
	for _, d := range diffs {
		nh := normLoginHeader(d.Header)
		if nh == "" || d.Live == "" || d.Recorded == "" {
			return false
		}
		k := loginPairKey{scope: scope, header: nh}
		if rec, ok := p.liveToRec[k][d.Live]; ok && rec != d.Recorded {
			return false
		}
		if live, ok := p.recToLive[k][d.Recorded]; ok && live != d.Live {
			return false
		}
	}
	return true
}

func (p *LoginHeaderPairs) bindLocked(scope string, diffs []LoginHeaderDiff) []loginBindingRecord {
	var added []loginBindingRecord
	for _, d := range diffs {
		nh := normLoginHeader(d.Header)
		if nh == "" || d.Live == "" || d.Recorded == "" {
			continue
		}
		k := loginPairKey{scope: scope, header: nh}
		if p.liveToRec[k] == nil {
			p.liveToRec[k] = make(map[string]string)
		}
		if p.recToLive[k] == nil {
			p.recToLive[k] = make(map[string]string)
		}
		rec := loginBindingRecord{key: k, live: d.Live, recorded: d.Recorded}
		if _, exists := p.liveToRec[k][d.Live]; !exists {
			p.liveToRec[k][d.Live] = d.Recorded
			rec.addedL = true
		}
		if _, exists := p.recToLive[k][d.Recorded]; !exists {
			p.recToLive[k][d.Recorded] = d.Live
			rec.addedR = true
		}
		if rec.addedL || rec.addedR {
			added = append(added, rec)
		}
	}
	return added
}

func (p *LoginHeaderPairs) allFreeOfOtherLiveLocked(scope string, diffs []LoginHeaderDiff) bool {
	for _, d := range diffs {
		nh := normLoginHeader(d.Header)
		if nh == "" || d.Live == "" || d.Recorded == "" {
			return false
		}
		k := loginPairKey{scope: scope, header: nh}
		if owner, ok := p.recToLive[k][d.Recorded]; ok && owner != d.Live {
			return false
		}
	}
	return true
}

func (p *LoginHeaderPairs) hasUnservedNotTakenByOtherLocked(scope string, diffsByCand [][]LoginHeaderDiff, isUnserved func(int) bool) bool {
	for i, diffs := range diffsByCand {
		if len(diffs) > 0 && isUnserved(i) && p.allFreeOfOtherLiveLocked(scope, diffs) {
			return true
		}
	}
	return false
}

func (p *LoginHeaderPairs) bindAdvanceLocked(scope string, diffs []LoginHeaderDiff) []loginBindingRecord {
	var added []loginBindingRecord
	for _, d := range diffs {
		nh := normLoginHeader(d.Header)
		if nh == "" || d.Live == "" || d.Recorded == "" {
			continue
		}
		k := loginPairKey{scope: scope, header: nh}
		if p.liveToRec[k] == nil {
			p.liveToRec[k] = make(map[string]string)
		}
		if p.recToLive[k] == nil {
			p.recToLive[k] = make(map[string]string)
		}
		rec := loginBindingRecord{key: k, live: d.Live, recorded: d.Recorded}
		if prev, exists := p.liveToRec[k][d.Live]; !exists {
			p.liveToRec[k][d.Live] = d.Recorded
			rec.addedL = true
		} else if prev != d.Recorded {
			p.liveToRec[k][d.Live] = d.Recorded
			rec.updatedL = true
			rec.prevRec = prev
		}
		if _, exists := p.recToLive[k][d.Recorded]; !exists {
			p.recToLive[k][d.Recorded] = d.Live
			rec.addedR = true
		}
		if rec.addedL || rec.updatedL || rec.addedR {
			added = append(added, rec)
		}
	}
	return added
}

func (p *LoginHeaderPairs) makeRollback(added []loginBindingRecord) func() {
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
				} else if rec.updatedL && p.liveToRec[rec.key][rec.live] == rec.recorded {
					p.liveToRec[rec.key][rec.live] = rec.prevRec
				}
				if rec.addedR && p.recToLive[rec.key][rec.recorded] == rec.live {
					delete(p.recToLive[rec.key], rec.recorded)
				}
			}
		})
	}
}

func sameLoginDiffs(a, b []LoginHeaderDiff) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 1 {
		return normLoginHeader(a[0].Header) == normLoginHeader(b[0].Header) && a[0].Recorded == b[0].Recorded
	}
	seen := make(map[string]string, len(a))
	for _, d := range a {
		seen[normLoginHeader(d.Header)] = d.Recorded
	}
	for _, d := range b {
		if rec, ok := seen[normLoginHeader(d.Header)]; !ok || rec != d.Recorded {
			return false
		}
	}
	return len(seen) == len(b)
}
