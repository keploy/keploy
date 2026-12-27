package http

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// ownedIndexes keeps an HTTP parser's last index of an open test's own
// recordings (integrations.SharedReads' OwnedRecordings), for one store, one
// view and one url noise: the strict pass's (strictOwned) or the learn
// step's (learnOwned). A view's own recordings never change while it lasts,
// so a test's calls file them once, at its first, and each call then reads
// what is left of its bucket (OwnedUnansweredAt), never every recording the
// test has not answered: a test that owns many recordings costs a call what
// one that owns few does.
//
// An index holds positions in the view's list and keys made from the
// recordings' paths, never the recordings: each call reads the list of the
// view open now (OwnedRecordings), so a test's recordings go with its view,
// whatever the parser keeps until its next call.
type pendingOwnedBuild[T any] struct {
	done chan struct{}
	ix   T
	ok   bool
}

type ownedIndexes[T any] struct {
	mu      sync.Mutex
	key     ownedIndexKey
	last    T
	has     bool
	pending map[ownedIndexKey]*pendingOwnedBuild[T]
}

// ownedIndexKey names what an ownedIndexes index is of: the store the reads
// are held from (base), the view whose own recordings it files, and the url
// noise their paths are masked with.
type ownedIndexKey struct {
	store integrations.MockMemDb
	view  uint64
	url   string
}

// of is the index of the open test's own recordings sr reads now, for base,
// with url the url noise its paths are masked with, built from the view's
// list where none is kept for it, the view's number, and its list, which the
// index's positions are of; false while no test is open or ctx ended.
// Concurrent callers for the same view coalesce behind a single builder,
// waiting on its completion or on their own context. The view's list is the
// store's and is never changed here.
func (x *ownedIndexes[T]) of(ctx context.Context, base integrations.MockMemDb, sr integrations.SharedReads, url string, build func(owned []*models.Mock) T) (T, uint64, []*models.Mock, bool) {
	var none T
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if ctx.Err() != nil {
			return none, 0, nil, false
		}
		view, owned, ok := sr.OwnedRecordings()
		if !ok {
			return none, 0, nil, false
		}
		key := ownedIndexKey{store: base, view: view, url: url}
		x.mu.Lock()
		if x.has && x.key == key {
			ix := x.last
			x.mu.Unlock()
			return ix, view, owned, true
		}
		if p := x.pending[key]; p != nil {
			x.mu.Unlock()
			select {
			case <-p.done:
			case <-ctx.Done():
				return none, 0, nil, false
			}
			if p.ok {
				if curView, curOwned, curOK := sr.OwnedRecordings(); curOK && curView == view {
					return p.ix, curView, curOwned, true
				}
			}
			continue
		}
		// The kept index is of another test's view: let go of it, and of the
		// recordings it holds, now rather than at the next build.
		x.last, x.key, x.has = none, ownedIndexKey{}, false
		p := &pendingOwnedBuild[T]{done: make(chan struct{})}
		if x.pending == nil {
			x.pending = make(map[ownedIndexKey]*pendingOwnedBuild[T], 1)
		}
		x.pending[key] = p
		x.mu.Unlock()

		// And when base lets its recordings go (a staging, its Close), let go
		// of what is kept of base then, rather than at the next call, which may
		// come only in a later set, or never.
		integrations.WhenRestaged(base, x, func() { x.release(base) })

		var (
			ix    T
			built bool
		)
		func() {
			defer func() {
				stillCurrent := false
				if built {
					if curView, _, curOK := sr.OwnedRecordings(); curOK && curView == view {
						stillCurrent = true
					}
				}
				x.mu.Lock()
				if built {
					p.ix, p.ok = ix, true
					if stillCurrent && (!x.has || x.key == key) {
						x.last, x.key, x.has = ix, key, true
					}
				}
				if x.pending[key] == p {
					delete(x.pending, key)
				}
				close(p.done)
				x.mu.Unlock()
			}()
			if ctx.Err() != nil {
				return
			}
			ix = build(owned)
			built = true
		}()
		if !built {
			return none, 0, nil, false
		}
		if curView, _, curOK := sr.OwnedRecordings(); !curOK || curView != view {
			x.releaseKey(key)
		}
		return ix, view, owned, true
	}
}

// releaseKey drops x.last only if it still holds key, never evicting a newer
// view's index cached concurrently.
func (x *ownedIndexes[T]) releaseKey(key ownedIndexKey) {
	var none T
	x.mu.Lock()
	if x.has && x.key == key {
		x.last, x.key, x.has = none, ownedIndexKey{}, false
	}
	x.mu.Unlock()
}

// release lets go of what x keeps of store.
func (x *ownedIndexes[T]) release(store integrations.MockMemDb) {
	var none T
	x.mu.Lock()
	if x.has && x.key.store == store {
		x.last, x.key, x.has = none, ownedIndexKey{}, false
	}
	x.mu.Unlock()
}

// ownedLive is what is left of the positions at of the open test's view
// numbered view (OwnedUnansweredAt), and the staging generation they are of:
// false where that view is no longer the open test's, or the shared part
// moved from key's, when the call reads the store instead. The generation is
// sampled before the read, and the shared part after it, as the reads of an
// index of the shared part are (integrations.SharedReads).
func ownedLive(sr integrations.SharedReads, key learnIndexKey, view uint64, at []int) (uint64, []int, bool) {
	gen := sr.StagingGenerationByKind(models.HTTP)
	live, ok := sr.OwnedUnansweredAt(view, at)
	if !ok {
		return 0, nil, false
	}
	if again, ok := sr.SharedGeneration(models.HTTP); !ok || again != key.shared {
		return 0, nil, false
	}
	return gen, live, true
}

// strictOwned is the strict pass's index of an open test's own recordings
// (ownedIndexes): the positions in the view's list of the HTTP recordings
// that declare no variables and recorded a request, in the list's order,
// filed under their method and masked path (strictKey), those that learned a
// place of their URL under their method alone (learnsURL: a call of another
// path of the method may be them), and the positions of those that declare
// variables (vars), which the variable pass reads for every call. bodies are
// buckets of byKey filed by their recordings' bodies (plainPrint), each on
// the first call that reads it so: a test that owns many recordings of one
// path costs a call what one that owns few does too.
type strictOwned struct {
	byKey  map[string][]int
	byURL  map[string][]int
	vars   []int
	bodies *bodyFilings
	// fastCursorMu guards fastCursors, a forward-only per-route cursor over
	// byKey[key] for O(1) sequential dynamic/binary matching within this test.
	fastCursorMu sync.Mutex
	fastCursors  map[string]int
	// noKnownLoginsMu guards noKnownLogins, lazily caching whether byKey[key]
	// contains zero recordings with a known (unmasked) login identity under a
	// given header noise set.
	noKnownLoginsMu sync.Mutex
	noKnownLogins   map[string]bool
	// queryMu guards byQuery, lazily filing large empty-body buckets (>16
	// entries) by canonical query string under urlNoise.
	queryMu sync.RWMutex
	byQuery map[string]*queryBucket
	// equalLeaf caches per-route raw equal-leaf inverted buckets (single-flight,
	// ctx-aware) over fixed recording pointers.
	equalLeaf equalLeafBucketCache
	// ownedExactMu guards ownedExactCursor, ownedCursorGen, ownedUniformHeaders,
	// ownedInFlight, and ownedReleaseEpoch for O(1) non-colliding exact-match
	// claiming across concurrent in-test callers on immutable curOwned slices
	// (scoped to one open test view).
	ownedExactMu        sync.Mutex
	ownedExactCursor    map[ownedSliceKey]int
	ownedCursorGen      uint64
	ownedUniformHeaders map[ownedSliceKey]bool
	ownedInFlight       map[int]struct{}
	ownedReleaseEpoch   uint64
}

type ownedSliceKey struct {
	first  *int
	length int
}

// hasUniformHeaders reports whether every recording in the stable slice at has
// identical ranking Spec.HTTPReq.Header entries (ignoring non-ranking headers
// skipped by strict_header_rule.go:170 such as host, content-length, keploy*,
// request-meaning headers, and per-call trace/request-id headers), computed
// lazily once per (view, at). When true, all candidates tie on ordinary-header
// value ranking so the first unused candidate wins even when a live ordinary
// header (e.g. User-Agent) changed from the recording.
func (o *strictOwned) hasUniformHeaders(ck ownedSliceKey, useCache bool, at []int, owned []*models.Mock) bool {
	if !useCache || len(at) <= 1 {
		return false
	}
	o.ownedExactMu.Lock()
	if v, ok := o.ownedUniformHeaders[ck]; ok {
		o.ownedExactMu.Unlock()
		return v
	}
	o.ownedExactMu.Unlock()

	uniform := true
	first := owned[at[0]]
	if first == nil || first.Spec.HTTPReq == nil {
		uniform = false
	} else {
		h0 := first.Spec.HTTPReq.Header
		ref := make(map[string]string, len(h0))
		refEntries := make([]rankingHeaderEntry, 0, len(h0))
		for k, v := range h0 {
			lk, ok := isRankingHeaderKey(k)
			if !ok {
				continue
			}
			if prev, dup := ref[lk]; dup {
				if prev != v {
					uniform = false
					break
				}
				continue
			}
			ref[lk] = v
			refEntries = append(refEntries, rankingHeaderEntry{origKey: k, lower: lk, val: v})
		}
		if uniform {
			for _, p := range at[1:] {
				m := owned[p]
				if m == nil || m.Spec.HTTPReq == nil || !sameRecordedRankingHeaders(ref, refEntries, m.Spec.HTTPReq.Header) {
					uniform = false
					break
				}
			}
		}
	}

	o.ownedExactMu.Lock()
	if o.ownedUniformHeaders == nil {
		o.ownedUniformHeaders = make(map[ownedSliceKey]bool, 4)
	}
	o.ownedUniformHeaders[ck] = uniform
	o.ownedExactMu.Unlock()
	return uniform
}

type rankingHeaderEntry struct {
	origKey string
	lower   string
	val     string
}

func isRankingHeaderKey(hk string) (string, bool) {
	lk := strings.ToLower(hk)
	if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
		return "", false
	}
	return lk, true
}

func sameRecordedRankingHeaders(ref map[string]string, refEntries []rankingHeaderEntry, b map[string]string) bool {
	for k, bv := range b {
		lk, ok := isRankingHeaderKey(k)
		if !ok {
			continue
		}
		if rv, exists := ref[lk]; !exists || rv != bv {
			return false
		}
	}
	for _, e := range refEntries {
		if bv, ok := b[e.origKey]; ok {
			if bv != e.val {
				return false
			}
			continue
		}
		found := false
		for k, bv := range b {
			if strings.EqualFold(k, e.lower) {
				if bv != e.val {
					return false
				}
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (o *strictOwned) releaseEpoch() uint64 {
	o.ownedExactMu.Lock()
	ep := o.ownedReleaseEpoch
	o.ownedExactMu.Unlock()
	return ep
}

// peekNextOwnedExact returns the earliest non-spent, non-in-flight position in
// at starting from max(startIdx, cursor) WITHOUT reserving it in ownedInFlight
// and WITHOUT invoking store callbacks (mockSpent/spent) while holding
// ownedExactMu (preventing any lock-order inversion with store locks/hooks).
// Callers must run all fit and header-ranking guards first and only then call
// claimOwnedInFlight so a non-matching caller never blocks or skips another
// caller's recording. When stagingGen changes (e.g. ReleaseExactTest gave back
// recordings in the same view), ownedExactCursor is cleared immediately.
func (o *strictOwned) peekNextOwnedExact(
	ck ownedSliceKey,
	useCursor bool,
	stagingGen uint64,
	at []int,
	owned []*models.Mock,
	startIdx int,
	allowAdvance bool,
	mockSpent func(string) bool,
	spent func(*models.Mock) bool,
) (idx int, pos int, m *models.Mock, skippedBusy bool, epoch uint64, ok bool) {
	o.ownedExactMu.Lock()
	if stagingGen != 0 && stagingGen != o.ownedCursorGen {
		clear(o.ownedExactCursor)
		o.ownedCursorGen = stagingGen
	}
	cur := 0
	if useCursor {
		cur = o.ownedExactCursor[ck]
		if cur < 0 || cur > len(at) {
			cur = 0
		}
	}
	epoch = o.ownedReleaseEpoch
	o.ownedExactMu.Unlock()

	i := startIdx
	if useCursor && i < cur {
		i = cur
	}
	advancing := useCursor && allowAdvance && i == cur
	advancedTo := cur

	commitAdvance := func() {
		if !advancing || advancedTo <= cur {
			return
		}
		o.ownedExactMu.Lock()
		if stagingGen == 0 || stagingGen == o.ownedCursorGen {
			if o.ownedExactCursor == nil {
				o.ownedExactCursor = make(map[ownedSliceKey]int, 4)
			}
			if advancedTo > o.ownedExactCursor[ck] {
				o.ownedExactCursor[ck] = advancedTo
			}
		}
		o.ownedExactMu.Unlock()
	}

	for i < len(at) {
		p := at[i]
		cand := owned[p]
		// Check store spent state strictly outside ownedExactMu.
		if cand == nil || mockSpent(cand.Name) || spent(cand) {
			i++
			if advancing {
				advancedTo = i
			}
			continue
		}
		o.ownedExactMu.Lock()
		_, busy := o.ownedInFlight[p]
		if !busy {
			if advancing && advancedTo > cur && (stagingGen == 0 || stagingGen == o.ownedCursorGen) {
				if o.ownedExactCursor == nil {
					o.ownedExactCursor = make(map[ownedSliceKey]int, 4)
				}
				if advancedTo > o.ownedExactCursor[ck] {
					o.ownedExactCursor[ck] = advancedTo
				}
			}
			ep := o.ownedReleaseEpoch
			o.ownedExactMu.Unlock()
			return i, p, cand, skippedBusy, ep, true
		}
		o.ownedExactMu.Unlock()
		skippedBusy = true
		advancing = false
		i++
	}
	commitAdvance()
	o.ownedExactMu.Lock()
	ep := o.ownedReleaseEpoch
	o.ownedExactMu.Unlock()
	return i, -1, nil, skippedBusy, ep, false
}

// claimOwnedInFlight marks pos as in-flight ONLY after the caller has verified
// that cand fits and is unbeatable, checking store spent state strictly
// outside ownedExactMu. If skippedBusy is true and another caller released a
// skipped earlier recording without serving it (ownedReleaseEpoch changed
// since startEpoch), epochChanged is returned true so the caller declines to
// the full path instead of silently serving a later recording.
func (o *strictOwned) claimOwnedInFlight(
	pos int,
	skippedBusy bool,
	startEpoch uint64,
	cand *models.Mock,
	mockSpent func(string) bool,
	spent func(*models.Mock) bool,
) (claimed bool, epochChanged bool) {
	if cand == nil || mockSpent(cand.Name) || spent(cand) {
		return false, false
	}
	o.ownedExactMu.Lock()
	defer o.ownedExactMu.Unlock()
	if skippedBusy && o.ownedReleaseEpoch != startEpoch {
		return false, true
	}
	if _, busy := o.ownedInFlight[pos]; busy {
		return false, false
	}
	if o.ownedInFlight == nil {
		o.ownedInFlight = make(map[int]struct{}, 8)
	}
	o.ownedInFlight[pos] = struct{}{}
	return true, false
}

// releaseOwnedExact releases pos from ownedInFlight. When served is false and
// stillUnused is true (the holder gave back an unused recording),
// ownedReleaseEpoch is incremented so any concurrent caller that skipped pos
// as busy declines to the full path. When served, useCursor, and advanceCursor
// are all true and stagingGen matches ownedCursorGen, ownedExactCursor[ck]
// advances past idx.
func (o *strictOwned) releaseOwnedExact(ck ownedSliceKey, useCursor bool, stagingGen uint64, idx, pos int, advanceCursor, served, stillUnused bool) {
	o.ownedExactMu.Lock()
	delete(o.ownedInFlight, pos)
	if !served {
		if stillUnused {
			o.ownedReleaseEpoch++
		}
	} else if useCursor && advanceCursor && (stagingGen == 0 || stagingGen == o.ownedCursorGen) {
		if o.ownedExactCursor == nil {
			o.ownedExactCursor = make(map[ownedSliceKey]int, 4)
		}
		if idx+1 > o.ownedExactCursor[ck] {
			o.ownedExactCursor[ck] = idx + 1
		}
	}
	o.ownedExactMu.Unlock()
}

func (o *strictOwned) queryBucketFor(key string, entries []*models.Mock, exact []int, urlNoise []*regexp.Regexp) *queryBucket {
	o.queryMu.RLock()
	qb := o.byQuery[key]
	o.queryMu.RUnlock()
	if qb != nil {
		return qb
	}
	built := buildQueryBucket(entries, exact, urlNoise)
	o.queryMu.Lock()
	if o.byQuery == nil {
		o.byQuery = make(map[string]*queryBucket, 4)
	}
	if existing := o.byQuery[key]; existing != nil {
		o.queryMu.Unlock()
		return existing
	}
	o.byQuery[key] = built
	o.queryMu.Unlock()
	return built
}

func (o *strictOwned) bucketHasNoKnownLogins(key string, entries []*models.Mock, n strictNoise) bool {
	pos := o.byKey[key]
	if len(pos) == 0 {
		return true
	}
	cacheKey := key + "\x00" + headerNoiseKey(n.header)
	o.noKnownLoginsMu.Lock()
	if v, ok := o.noKnownLogins[cacheKey]; ok {
		o.noKnownLoginsMu.Unlock()
		return v
	}
	o.noKnownLoginsMu.Unlock()

	noKnown := sliceHasNoKnownLogins(entries, pos, n)
	o.noKnownLoginsMu.Lock()
	if o.noKnownLogins == nil {
		o.noKnownLogins = make(map[string]bool)
	}
	o.noKnownLogins[cacheKey] = noKnown
	o.noKnownLoginsMu.Unlock()
	return noKnown
}

func (o *strictOwned) getFastCursor(key string) int {
	o.fastCursorMu.Lock()
	defer o.fastCursorMu.Unlock()
	return o.fastCursors[key]
}

func (o *strictOwned) advanceFastCursor(key string, next int) {
	if next <= 0 {
		return
	}
	o.fastCursorMu.Lock()
	defer o.fastCursorMu.Unlock()
	if o.fastCursors == nil {
		o.fastCursors = make(map[string]int)
	}
	if next > o.fastCursors[key] {
		o.fastCursors[key] = next
	}
}

func buildStrictOwned(owned []*models.Mock, n strictNoise) *strictOwned {
	ix := &strictOwned{byKey: map[string][]int{}, byURL: map[string][]int{}, bodies: newBodyFilings(&strictBodyFilings)}
	for p, m := range owned {
		if m == nil || m.Kind != models.HTTP || isOpenAtStop(m) || isExpectContinueRefused(m) {
			continue
		}
		if hasVariables(m) {
			ix.vars = append(ix.vars, p)
			continue
		}
		if m.Spec.HTTPReq == nil {
			continue
		}
		if learnsURL(m) {
			method := string(m.Spec.HTTPReq.Method)
			ix.byURL[method] = append(ix.byURL[method], p)
			continue
		}
		k := fastStrictKey(m, n)
		ix.byKey[k] = append(ix.byKey[k], p)
	}
	return ix
}

// at is the positions a strict call of the sieve's method and masked path
// may be, in the list's order, then those that declare variables.
func (ix *strictOwned) at(s strictSieve) []int {
	return ix.join(ix.byKey[s.method+" "+s.masked], ix.byURL[s.method])
}

// atBody is at for a call whose body has the print returned lazily by
// livePrintFn (livePrint): of its method and masked path, when the bucket has
// more than one recording, only the recordings of that print, masked-print
// matches (strictMaskedPrint), and those whose body does not compare plainly,
// of the view's list owned, which the index is of. Single-recording buckets
// skip printing so a large exact-byte match avoids scanning the body twice.
func (ix *strictOwned) atBody(ctx context.Context, s strictSieve, owned []*models.Mock, input *req, n strictNoise, envActive, declaresSources bool, livePrintFn func() (uint64, bool)) ([]int, error) {
	at, _, err := ix.atBodyWithStability(ctx, s, owned, input, n, envActive, declaresSources, livePrintFn)
	return at, err
}

// atBodyWithStability returns the candidate positions and reports whether the
// returned slice is a stable, cached slice owned by ix (true) rather than a
// freshly allocated merged slice (false). Callers only cache cursors in
// ownedExactCursor for stable slices so mixed buckets never grow the map.
func (ix *strictOwned) atBodyWithStability(ctx context.Context, s strictSieve, owned []*models.Mock, input *req, n strictNoise, envActive, declaresSources bool, livePrintFn func() (uint64, bool)) ([]int, bool, error) {
	key := s.method + " " + s.masked
	exact := ix.byKey[key]
	stable := true
	liveBody := input.body
	if len(exact) > 1 {
		if body, printed := livePrintFn(); printed {
			b, err := ix.bodies.fileMasked(ctx, key, exact,
				func(p int) (uint64, bool) { return plainPrint(owned[p]) },
				func(p int, cache map[string]*bodyNoiseMask) (*bodyNoiseMask, uint64, bool) {
					return strictMaskedPrint(owned[p], cache)
				},
			)
			if err != nil {
				return nil, false, err
			}
			exact = b.ofMasked(body, func(mask *bodyNoiseMask) (uint64, bool) {
				return streamBodyPrintMasked(liveBody, mask)
			})
			stable = len(b.masked) == 0 && (len(b.rest) == 0 || len(b.byPrint[body]) == 0)
		} else if !envActive && !declaresSources && !n.body.Empty() && len(liveBody) > 0 {
			if bKey, ok := bodyNoiseCacheKey(n); ok && !headerContentTypeNoisy(n) {
				mt := mediaTypeKey(input.header.Get("Content-Type"))
				if mt != "application/x-www-form-urlencoded" && !isMultipartMediaType(mt) {
					if liveSum, okSum := input.cachedNoiseBodyPrint(bKey, n.body); okSum {
						b, err := ix.bodies.file(ctx, key+"\x00bn:"+bKey, exact,
							func(p int) (uint64, bool) { return recordedBodyNoisePrint(owned[p], n) },
						)
						if err != nil {
							return nil, false, err
						}
						exact = b.of(liveSum)
						stable = len(b.masked) == 0 && (len(b.rest) == 0 || len(b.byPrint[liveSum]) == 0)
					}
				}
			}
		}
		if len(exact) > 16 && len(liveBody) == 0 && !envActive && !declaresSources && input.url != nil {
			if cq, cqOK := canonicalQueryStringForFP(input.url.RawQuery, n.url); cqOK {
				qb := ix.queryBucketFor(key, owned, ix.byKey[key], n.url)
				exact = qb.of(cq)
				stable = len(qb.rest) == 0 || len(qb.byQuery[cq]) == 0
			}
		}
	}
	wide := ix.byURL[s.method]
	if len(wide) > 0 || len(ix.vars) > 0 {
		stable = false
	}
	return ix.join(exact, wide), stable, nil
}

// join is exact and wide, in the list's order, then those that declare
// variables.
func (ix *strictOwned) join(exact, wide []int) []int {
	if len(wide) == 0 && len(ix.vars) == 0 {
		return exact
	}
	out := make([]int, 0, len(exact)+len(wide)+len(ix.vars))
	out = append(append(out, exact...), wide...)
	if len(wide) > 0 && len(exact) > 0 {
		slices.Sort(out)
	}
	return append(out, ix.vars...)
}

// learnOwned is the learn step's index of an open test's own recordings
// (ownedIndexes): the HTTP recordings that declare no variables and recorded
// a request, in recorded order (inRecordedOrder), by rank: each one's
// position in the view's list (pos) and masked path (masked), filed under
// its method and masked path, and those a segment of whose path may be
// excused (learnsWide) under their method and segment count too, as
// buildLearnIndex files them.
type learnOwned struct {
	pos     []int
	masked  []string
	url     []*regexp.Regexp
	byPath  map[string][]int
	wild    map[string][]int
	allCur  map[string]*atomic.Int64
	wildCur map[string]*atomic.Int64
	// bodies are buckets of byPath filed by their recordings' requests
	// (learnPlainPrint), each on the first call that reads it so.
	bodies *bodyFilings
}

func buildLearnOwned(owned []*models.Mock, n learnNoise) *learnOwned {
	ix := &learnOwned{url: n.url, byPath: map[string][]int{}, wild: map[string][]int{}, bodies: newBodyFilings(&learnBodyFilings)}
	for p, m := range owned {
		if m != nil && m.Kind == models.HTTP && m.Spec.HTTPReq != nil && !hasVariables(m) && !isOpenAtStop(m) && !isExpectContinueRefused(m) {
			ix.pos = append(ix.pos, p)
		}
	}
	// inRecordedOrder's order: a stable sort of the list's order.
	sort.SliceStable(ix.pos, func(i, j int) bool { return recordedFirst(owned[ix.pos[i]], owned[ix.pos[j]]) })
	for r, p := range ix.pos {
		m := owned[p]
		rp := recordedParts(m)
		// A copy: the masked path may be a part of the recording's URL,
		// which the index would otherwise keep.
		masked := strings.Clone(n.maskedPath(rp.path))
		ix.masked = append(ix.masked, masked)
		pk := rp.method + " " + masked
		ps := append(ix.byPath[pk], r)
		ix.byPath[pk] = ps
		if len(ps) == 2 {
			if ix.allCur == nil {
				ix.allCur = map[string]*atomic.Int64{}
			}
			ix.allCur[pk] = &atomic.Int64{}
		}
		if learnsWide(m) {
			w := rp.method + " " + strconv.Itoa(segmentCount(masked))
			ws := append(ix.wild[w], r)
			ix.wild[w] = ws
			if len(ws) == 2 {
				if ix.wildCur == nil {
					ix.wildCur = map[string]*atomic.Int64{}
				}
				ix.wildCur[w] = &atomic.Int64{}
			}
		}
	}
	return ix
}

// filePath lazily files byPath[key] by learnPlainPrint and learnMaskedPrint,
// sharing the filed bodyBucket between replay's ranksBody and record's
// full-round fast path.
func (ix *learnOwned) filePath(ctx context.Context, key string, exact []int, owned []*models.Mock) (*bodyBucket, error) {
	ln := learnNoise{url: ix.url}
	return ix.bodies.fileMasked(ctx, key, exact,
		func(r int) (uint64, bool) {
			m := owned[ix.pos[r]]
			return learnPlainPrint(m, recordedParts(m), ln)
		},
		func(r int, cache map[string]*bodyNoiseMask) (*bodyNoiseMask, uint64, bool) {
			m := owned[ix.pos[r]]
			return learnMaskedPrint(m, recordedParts(m), ln, cache)
		},
	)
}

// ranksBody are the entries a call of method whose masked path is masked may
// be, in recorded order: those of its method and masked path, and those of
// its method and segment count a segment of whose path may be excused
// (learnIndex.positions' rule). Where the bucket has more than one recording
// and livePrintFn returns a print (learnLivePrint), only the recordings of
// that print, matching masked groups (liveMaskedFn), and those whose request
// the learn step does not compare plainly, of the view's list owned.
func (ix *learnOwned) ranksBody(ctx context.Context, method, masked string, owned []*models.Mock, livePrintFn func() (uint64, bool), liveMaskedFn func(*bodyNoiseMask) (uint64, bool)) ([]int, error) {
	key := method + " " + masked
	exact := ix.byPath[key]
	if len(exact) > 1 {
		if body, printed := livePrintFn(); printed {
			b, err := ix.filePath(ctx, key, exact, owned)
			if err != nil {
				return nil, err
			}
			exact = b.ofMasked(body, liveMaskedFn)
		}
	}
	return joinWild(exact, ix.wild[method+" "+strconv.Itoa(segmentCount(masked))]), nil
}
