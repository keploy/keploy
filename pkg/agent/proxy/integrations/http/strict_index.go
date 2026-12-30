package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

// strictIndex is the strict pass's index of the HTTP recordings a store's
// reads gave at one staging generation (integrations.StagingGenerations):
// the pool matchCascade hands strictServe, in its order (the per-test read's
// HTTP recordings, then the session read's), filed under its method and its
// path with keploy.yml's url noise masked, as strictSieve reads them. A
// recording that learned a place of its URL (learnsURL) is filed under its
// method alone, since strictSieve lets a call of any path be it. So a strict
// call compares the recordings that may be it, not the whole staged set.
//
// While the generation holds, the store's reads are what they were when it
// began, less the mocks MockSpent reports (a consume under exact serving), so
// the index, less those and less what a test kept for its repeats and is
// over with (integrations.SpentReader), is the pool a read would give.
// While a test is open the index is of the shared part of its reads, beside
// the test's unanswered recordings read for each call (learnIndex,
// strictLook).
//
// A recording that declares variables is the variable pass's, which serves
// those before the strict pass: the index keeps them aside (vars), so a call
// runs the variable pass over them and the test's own, less what is spent,
// as it would over a read, and goes on to the strict pass's bucket only when
// none fits (strictIndexed).
type strictIndex struct {
	gen     uint64
	entries []*models.Mock
	// split: entries[:split] are the per-test read's, the rest the session
	// read's.
	split  int
	byPath map[string][]int
	wild   map[string][]int
	// vars are the reads' HTTP recordings that declare variables, in their
	// order: vars[:varSplit] the per-test read's, the rest the session
	// read's.
	vars     []*models.Mock
	varSplit int
	// bodies are buckets of byPath filed by their recordings' bodies
	// (plainPrint), each on the first call that reads it so.
	bodies *bodyFilings
	// fastCursorMu guards fastCursors, a forward-only per-route first-unused
	// index into byPath[key] for O(1) sequential dynamic/binary matching.
	fastCursorMu    sync.Mutex
	fastCursorStamp uint64
	fastCursors     map[string]int
	// uniformMu guards uniformPlain, lazily recording whether every mock in
	// byPath[key] is an identical plain recording in recordedBefore order with
	// identical consume/lifetime settings (enabling O(1) exact-fit checks).
	uniformMu          sync.Mutex
	uniformPlain       map[string]bool
	uniformCursorMu    sync.Mutex
	uniformCursorStamp uint64
	uniformCursors     map[string]int
	// noKnownLoginsMu guards noKnownLogins, lazily caching whether byPath[key]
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
}

func (ix *strictIndex) queryBucketFor(key string, exact []int, n strictNoise) *queryBucket {
	ix.queryMu.RLock()
	qb := ix.byQuery[key]
	ix.queryMu.RUnlock()
	if qb != nil {
		return qb
	}
	built := buildQueryBucket(ix.entries, exact, n.url)
	ix.queryMu.Lock()
	if ix.byQuery == nil {
		ix.byQuery = make(map[string]*queryBucket, 4)
	}
	if existing := ix.byQuery[key]; existing != nil {
		ix.queryMu.Unlock()
		return existing
	}
	ix.byQuery[key] = built
	ix.queryMu.Unlock()
	return built
}

func (ix *strictIndex) isUniformPlainBucket(key string) bool {
	pos := ix.byPath[key]
	if len(pos) <= 16 {
		return false
	}
	ix.uniformMu.Lock()
	if v, ok := ix.uniformPlain[key]; ok {
		ix.uniformMu.Unlock()
		return v
	}
	ix.uniformMu.Unlock()

	uniform := true
	first := ix.entries[pos[0]]
	if first == nil || first.Spec.HTTPReq == nil || httpMockHasRequestNoise(first) || len(first.Spec.Clocks) > 0 || len(first.Spec.ReqBodyNoise) > 0 ||
		isOpenAtStop(first) || isExpectContinueRefused(first) || first.Spec.Metadata[models.BootEpochMetadataKey] != "" {
		uniform = false
	}
	if uniform {
		prev := first
		for _, p := range pos[1:] {
			m := ix.entries[p]
			if m == nil || m.Spec.HTTPReq == nil || httpMockHasRequestNoise(m) || len(m.Spec.Clocks) > 0 || len(m.Spec.ReqBodyNoise) > 0 ||
				isOpenAtStop(m) || isExpectContinueRefused(m) || m.Spec.Metadata[models.BootEpochMetadataKey] != "" ||
				m.TestModeInfo.Consume != first.TestModeInfo.Consume || m.TestModeInfo.Lifetime != first.TestModeInfo.Lifetime ||
				recordedBefore(m, prev) ||
				!sameRecordedHTTPPlainRequest(first, m) {
				uniform = false
				break
			}
			prev = m
		}
	}
	ix.uniformMu.Lock()
	if ix.uniformPlain == nil {
		ix.uniformPlain = make(map[string]bool)
	}
	ix.uniformPlain[key] = uniform
	ix.uniformMu.Unlock()
	return uniform
}

// pickUniformPlain returns the single mock that strictServeFitsMode would
// serve from a verified uniform plain bucket byPath[key], advancing a
// per-route forward cursor in O(1) amortized time instead of copying and
// scanning all N bucket entries on every call.
func (ix *strictIndex) pickUniformPlain(key string, db integrations.MockMemDb, cs integrations.MockCursor, own func(*models.Mock) bool, mockSpent func(string) bool, spent func(*models.Mock) bool) (*models.Mock, bool) {
	pos := ix.byPath[key]
	if len(pos) == 0 {
		return nil, false
	}
	stamp := effectiveCursorStamp(db, ix.gen)
	ix.uniformCursorMu.Lock()
	if ix.uniformCursorStamp != stamp {
		ix.uniformCursorStamp = stamp
		ix.uniformCursors = nil
	}
	idx := ix.uniformCursors[key]
	if idx < 0 || idx >= len(pos) {
		idx = 0
	}
	if idx > 0 {
		prev := ix.entries[pos[idx-1]]
		prevDone := mockSpent(prev.Name) || spent(prev)
		if !prevDone && cs != nil {
			prevDone = cs.MockCursorIndex(servedKeyFor(prev, own != nil && own(prev)), 2) > 0
		}
		if !prevDone {
			idx = 0
		}
	}
	spentSeen := idx > 0
	var picked *models.Mock
	for idx < len(pos) {
		m := ix.entries[pos[idx]]
		if mockSpent(m.Name) || spent(m) {
			spentSeen = true
			idx++
			continue
		}
		if cs != nil {
			cur := cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2)
			if cur < 0 {
				picked = m
				break
			}
			if cur > 0 {
				idx++
				continue
			}
		}
		picked = m
		break
	}
	if picked == nil && cs != nil {
		for j := len(pos) - 1; j >= 0; j-- {
			m := ix.entries[pos[j]]
			if mockSpent(m.Name) || spent(m) {
				spentSeen = true
				continue
			}
			picked = m
			idx = j
			break
		}
	}
	if ix.uniformCursors == nil {
		ix.uniformCursors = make(map[string]int)
	}
	ix.uniformCursors[key] = idx
	ix.uniformCursorMu.Unlock()
	return picked, spentSeen
}

func (ix *strictIndex) bucketHasNoKnownLogins(key string, n strictNoise) bool {
	pos := ix.byPath[key]
	if len(pos) == 0 {
		return true
	}
	cacheKey := key + "\x00" + headerNoiseKey(n.header)
	ix.noKnownLoginsMu.Lock()
	if v, ok := ix.noKnownLogins[cacheKey]; ok {
		ix.noKnownLoginsMu.Unlock()
		return v
	}
	ix.noKnownLoginsMu.Unlock()

	noKnown := sliceHasNoKnownLogins(ix.entries, pos, n)
	ix.noKnownLoginsMu.Lock()
	if ix.noKnownLogins == nil {
		ix.noKnownLogins = make(map[string]bool)
	}
	ix.noKnownLogins[cacheKey] = noKnown
	ix.noKnownLoginsMu.Unlock()
	return noKnown
}

func (ix *strictIndex) getFastCursor(stamp uint64, key string) int {
	if stamp == 0 {
		return 0
	}
	ix.fastCursorMu.Lock()
	defer ix.fastCursorMu.Unlock()
	if ix.fastCursorStamp != stamp {
		ix.fastCursorStamp = stamp
		clear(ix.fastCursors)
		return 0
	}
	return ix.fastCursors[key]
}

func (ix *strictIndex) advanceFastCursor(stamp uint64, key string, next int) {
	if next <= 0 || stamp == 0 {
		return
	}
	ix.fastCursorMu.Lock()
	defer ix.fastCursorMu.Unlock()
	if ix.fastCursorStamp != stamp {
		ix.fastCursorStamp = stamp
		clear(ix.fastCursors)
	}
	if ix.fastCursors == nil {
		ix.fastCursors = make(map[string]int)
	}
	if next > ix.fastCursors[key] {
		ix.fastCursors[key] = next
	}
}

// strictIndexBuilds counts the strict indexes built, and strictVisits the
// recordings a strict call looked at (strictSieve's walk, or an index's bucket): what
// the rows count to see that one generation builds one index and that a call
// reads only its bucket.
var (
	strictIndexBuilds atomic.Int64
	strictVisits      atomic.Int64
)

// StrictIndexBuildCount returns the monotonic count of strict index builds
// (read-only instrumentation for verifying no per-consume index rebuilds).
func StrictIndexBuildCount() int64 { return strictIndexBuilds.Load() }

// StrictBodyFilingCount returns the monotonic count of strict body-bucket
// filings (read-only instrumentation for verifying no per-consume refilings).
func StrictBodyFilingCount() int64 { return strictBodyFilings.Load() }

// buildStrictIndex files the strict pool of the reads perTest and session.
func buildStrictIndex(gen uint64, perTest, session []*models.Mock, n strictNoise) *strictIndex {
	strictIndexBuilds.Add(1)
	total := len(perTest) + len(session)
	pathCap := total
	if pathCap > 65536 {
		pathCap = 65536
	}
	ix := &strictIndex{
		gen:     gen,
		entries: make([]*models.Mock, 0, total),
		byPath:  make(map[string][]int, pathCap),
		wild:    map[string][]int{},
		bodies:  newBodyFilings(&strictBodyFilings),
	}
	for i, mocks := range [][]*models.Mock{perTest, session} {
		if i == 1 {
			ix.split, ix.varSplit = len(ix.entries), len(ix.vars)
		}
		for _, m := range filterHTTPPrimary(mocks) {
			if hasVariables(m) {
				ix.vars = append(ix.vars, m)
				continue
			}
			r := m.Spec.HTTPReq
			if r == nil {
				continue // strictSieve: a recording of no request is no call
			}
			p := len(ix.entries)
			ix.entries = append(ix.entries, m)
			if learnsURL(m) {
				ix.wild[string(r.Method)] = append(ix.wild[string(r.Method)], p)
				continue
			}
			k := fastStrictKey(m, n)
			ix.byPath[k] = append(ix.byPath[k], p)
		}
	}
	return ix
}

// positions are the entries a call of the sieve's method and masked path may
// be (strictSieve.mayBe), in the pool's order: of its bucket, when the bucket
// has more than one recording and livePrintFn returns a print (livePrint),
// only the recordings of that print, matching masked groups
// (strictMaskedPrint), and those whose body does not compare plainly.
func (ix *strictIndex) positions(ctx context.Context, s strictSieve, input *req, n strictNoise, envActive, declaresSources bool, livePrintFn func() (uint64, bool)) ([]int, error) {
	key := s.method + " " + s.masked
	exact, wild := ix.byPath[key], ix.wild[s.method]
	liveBody := input.body
	if len(exact) > 1 {
		if body, printed := livePrintFn(); printed {
			b, err := ix.bodies.fileMasked(ctx, key, exact,
				func(p int) (uint64, bool) { return plainPrint(ix.entries[p]) },
				func(p int, cache map[string]*bodyNoiseMask) (*bodyNoiseMask, uint64, bool) {
					return strictMaskedPrint(ix.entries[p], cache)
				},
			)
			if err != nil {
				return nil, err
			}
			exact = b.ofMasked(body, func(mask *bodyNoiseMask) (uint64, bool) {
				return streamBodyPrintMasked(liveBody, mask)
			})
		} else if !envActive && !declaresSources && !n.body.Empty() && len(liveBody) > 0 {
			if bKey, ok := bodyNoiseCacheKey(n); ok && !headerContentTypeNoisy(n) {
				mt := mediaTypeKey(input.header.Get("Content-Type"))
				if mt != "application/x-www-form-urlencoded" && !isMultipartMediaType(mt) {
					if liveSum, okSum := input.cachedNoiseBodyPrint(bKey, n.body); okSum {
						b, err := ix.bodies.file(ctx, key+"\x00bn:"+bKey, exact,
							func(p int) (uint64, bool) { return recordedBodyNoisePrint(ix.entries[p], n) },
						)
						if err != nil {
							return nil, err
						}
						exact = b.of(liveSum)
					}
				}
			}
		}
		if len(exact) > 16 && len(liveBody) == 0 && !envActive && !declaresSources && input.url != nil {
			if cq, cqOK := canonicalQueryStringForFP(input.url.RawQuery, n.url); cqOK {
				qb := ix.queryBucketFor(key, ix.byPath[key], n)
				exact = qb.of(cq)
			}
		}
	}
	if len(wild) == 0 {
		return exact, nil
	}
	out := append(append(make([]int, 0, len(exact)+len(wild)), exact...), wild...)
	slices.Sort(out)
	return out, nil
}

// strictKey is what buildStrictIndex files m under, a recording that learned
// no place of its URL: its method and its path with the url noise masked.
func strictKey(m *models.Mock, n strictNoise) string {
	path, _ := recordedStrictURL(m)
	return string(m.Spec.HTTPReq.Method) + " " + strings.TrimPrefix(maskURLNoise(path, n.url), "/")
}

// fastStrictKey returns strictKey(m, n) without url.Parse allocations when
// url noise is empty and m carries a plain ASCII HTTP URL.
func fastStrictKey(m *models.Mock, n strictNoise) string {
	if len(n.url) == 0 {
		if method, path, ok := fastIndexedRequest(m); ok {
			return method + " " + strings.TrimPrefix(path, "/")
		}
	}
	return strictKey(m, n)
}

// strictIndexes keeps the last strictIndex an HTTP parser built
// (genIndexes): of a store's reads at one staging generation, and of the
// shared part of an open test's reads at one SharedGen
// (integrations.SharedReads).
type strictIndexes struct {
	genIndexes[*strictIndex]
	shared genIndexes[*strictIndex]
	// owned is the index of the open test's own recordings beside shared.
	owned ownedIndexes[*strictOwned]
}

// strictLook is the strict pass's indexed read for one call (learnLook's
// kind): an index, and for an index of the shared part of an open test's
// reads, the test's unanswered HTTP recordings the call of the sieve's
// method and path may be, read for the call through the index of the test's
// own (strictOwned), in their order, which lead each read (owned);
// ownedVars are the test's unanswered ones that declare variables
// (strictIndex.vars). gen is the staging generation the read is of.
type strictLook struct {
	ix          *strictIndex
	shared      bool
	singleOwned *models.Mock
	owned       []*models.Mock
	ownedVars   []*models.Mock
	ownedIx     *strictOwned
	ownedAll    []*models.Mock
	gen         uint64
}

// of is the strict pass's indexed read of what db reads now, for base, for a
// call of the sieve's method and path whose body print is computed lazily by
// livePrintFn (livePrint) when needed, or false where the call reads the store
// instead (learnIndexes.of's rule). err is ctx's, where it ends while the
// test's own recordings are filed by their bodies.
func (x *strictIndexes) of(ctx context.Context, base, db integrations.MockMemDb, n strictNoise, s strictSieve, input *req, envActive, declaresSources bool, livePrintFn func() (uint64, bool)) (strictLook, bool, error) {
	url := urlNoiseKey(n.url)
	if sr, ok := db.(integrations.SharedReads); ok {
		var perTest, session []*models.Mock
		ix, key, ok := x.shared.sharedOf(ctx, base, db, url, func() error {
			var ok bool
			if perTest, session, ok = sr.SharedMocks(); !ok {
				return errNoSharedReads
			}
			return nil
		}, func(key learnIndexKey) *strictIndex {
			return buildStrictIndex(key.gen, perTest, session, n)
		})
		if ok {
			if ctx.Err() != nil {
				return strictLook{}, false, ctx.Err()
			}
			view, owned, okOwned := sr.OwnedRecordings()
			if !okOwned {
				return strictLook{}, false, nil
			}
			if len(owned) <= 1 {
				var atBuf [1]int
				at := atBuf[:0]
				if len(owned) == 1 {
					if m := owned[0]; m != nil && m.Kind == models.HTTP && !isOpenAtStop(m) && !isExpectContinueRefused(m) {
						if hasVariables(m) {
							at = append(at, 0)
						} else if m.Spec.HTTPReq != nil {
							if learnsURL(m) {
								if string(m.Spec.HTTPReq.Method) == s.method {
									at = append(at, 0)
								}
							} else if strictKey(m, n) == s.method+" "+s.masked {
								at = append(at, 0)
							}
						}
					}
				}
				gen, live, okLive := ownedLive(sr, key, view, at)
				if !okLive {
					return strictLook{}, false, nil
				}
				look := strictLook{ix: ix, shared: true, ownedAll: owned, gen: gen}
				if len(live) == 1 {
					if m := owned[live[0]]; hasVariables(m) {
						look.ownedVars = []*models.Mock{m}
					} else {
						look.singleOwned = m
					}
				}
				return look, true, nil
			}
			own, view, owned, ok := x.owned.of(ctx, base, sr, url, func(owned []*models.Mock) *strictOwned { return buildStrictOwned(owned, n) })
			if !ok {
				if err := ctx.Err(); err != nil {
					return strictLook{}, false, err
				}
				return strictLook{}, false, nil
			}
			at, err := own.atBody(ctx, s, owned, input, n, envActive, declaresSources, livePrintFn)
			if err != nil {
				return strictLook{}, false, err
			}
			gen, live, ok := ownedLive(sr, key, view, at)
			if !ok {
				return strictLook{}, false, nil
			}
			look := strictLook{ix: ix, shared: true, ownedIx: own, ownedAll: owned, gen: gen}
			if len(live) == 1 {
				if m := owned[live[0]]; hasVariables(m) {
					look.ownedVars = []*models.Mock{m}
				} else {
					look.singleOwned = m
				}
			} else {
				for _, p := range live {
					if m := owned[p]; hasVariables(m) {
						look.ownedVars = append(look.ownedVars, m)
					} else {
						look.owned = append(look.owned, m)
					}
				}
			}
			return look, true, nil
		}
		if err := ctx.Err(); err != nil {
			return strictLook{}, false, err
		}
	}
	var perTest, session []*models.Mock
	ix, ok := x.genIndexes.of(ctx, base, db, url, func() error {
		var err error
		perTest, session, _, err = strictPool(db)
		return err
	}, func(key learnIndexKey) *strictIndex {
		return buildStrictIndex(key.gen, perTest, session, n)
	})
	if !ok {
		if err := ctx.Err(); err != nil {
			return strictLook{}, false, err
		}
		return strictLook{}, false, nil
	}
	return strictLook{ix: ix, gen: ix.gen}, true, nil
}

// variables are the recordings the variable pass reads for a call, as
// splitVariableMocks orders them out of a read's pool (the per-test read,
// then the session read, the test's own leading each, as candidates reads
// them), less what spent reports and, of the index, what mockSpent reports
// the store dropped since the generation began.
func (l strictLook) variables(mockSpent func(string) bool, spent func(*models.Mock) bool) []*models.Mock {
	if len(l.ix.vars) == 0 && len(l.ownedVars) == 0 {
		return nil
	}
	pool := make([]*models.Mock, 0, 2*len(l.ownedVars)+len(l.ix.vars))
	for _, part := range [][]*models.Mock{l.ix.vars[:l.ix.varSplit], l.ix.vars[l.ix.varSplit:]} {
		for _, m := range l.ownedVars {
			if !spent(m) {
				pool = append(pool, m)
			}
		}
		for _, m := range part {
			if !mockSpent(m.Name) && !spent(m) {
				pool = append(pool, m)
			}
		}
	}
	withVars, _ := splitVariableMocks(pool)
	return withVars
}

// candidates are the recordings a call of the sieve's method and masked path
// may be, in the pool's order (strictPool), less what spent reports (a test
// kept them for its repeats and is over with) and, of the index, what
// mockSpent reports the store dropped since the generation began. Of an index
// of an open test's shared part the pool is the per-test read (the test's
// unanswered recordings, then the tier's shared part) then the session read
// (the test's unanswered recordings, then the tier's shared part less those).
// livePrintFn lazily computes the call's body print (livePrint) when needed.
func (l strictLook) candidates(ctx context.Context, s strictSieve, input *req, n strictNoise, envActive, declaresSources bool, livePrintFn func() (uint64, bool), mockSpent func(string) bool, spent func(*models.Mock) bool) ([]*models.Mock, bool, error) {
	ps, err := l.ix.positions(ctx, s, input, n, envActive, declaresSources, livePrintFn)
	if err != nil {
		return nil, false, err
	}
	if l.shared && l.singleOwned != nil && len(ps) == 0 {
		if spent(l.singleOwned) {
			return nil, true, nil
		}
		return []*models.Mock{l.singleOwned, l.singleOwned}, false, nil
	}
	spentSeen := false
	var owned []*models.Mock
	if l.shared {
		// l.owned is the test's own the call may be already (strictOwned.at).
		if l.singleOwned != nil {
			if spent(l.singleOwned) {
				spentSeen = true
			} else {
				owned = []*models.Mock{l.singleOwned}
			}
		} else {
			for _, m := range l.owned {
				if spent(m) {
					spentSeen = true
				} else {
					owned = append(owned, m)
				}
			}
		}
	}
	out := make([]*models.Mock, 0, 2*len(owned)+len(ps))
	i := 0
	for _, perTest := range []bool{true, false} {
		out = append(out, owned...)
		for ; i < len(ps) && (ps[i] < l.ix.split) == perTest; i++ {
			m := l.ix.entries[ps[i]]
			if mockSpent(m.Name) || spent(m) {
				spentSeen = true
				continue
			}
			out = append(out, m)
		}
	}
	return out, spentSeen, nil
}

// spentReaderOf is db's account of the recordings a test kept for its
// repeats and is over with (integrations.WithoutSpent), or none.
func spentReaderOf(db integrations.MockMemDb) func(*models.Mock) bool {
	if sr, ok := db.(integrations.SpentReader); ok {
		return sr.Spent
	}
	return func(*models.Mock) bool { return false }
}

// strictPool is the pool matchCascade's strict pass reads: the reads' HTTP
// recordings (storeReads), less what a test kept for its repeats and is
// over with.
func strictPool(db integrations.MockMemDb) (perTest, session, pool []*models.Mock, err error) {
	perTest, session, combined, err := storeReads(db)
	if err != nil {
		return nil, nil, nil, err
	}
	return perTest, session, filterHTTPPrimary(integrations.WithoutSpent(db, combined)), nil
}

// storeReads are db's per-test and session reads, as matchCascade reads
// them, and both in one slice of its own, the per-test read's first: the
// pool the strict pass (strictPool) and the logs of a pass that read no
// pool (storePlaces) read.
func storeReads(db integrations.MockMemDb) (perTest, session, combined []*models.Mock, err error) {
	if perTest, err = db.GetPerTestMocksInWindow(); err != nil {
		return nil, nil, nil, err
	}
	//nolint:staticcheck // SA1019: the strict pass's own read (matchCascade), whose pool the index must be.
	if session, err = db.GetSessionMocks(); err != nil {
		return nil, nil, nil, err
	}
	combined = make([]*models.Mock, 0, len(perTest)+len(session))
	return perTest, session, append(append(combined, perTest...), session...), nil
}

// strictIndexed answers, under the proven switch, a call the strict pass
// finds in its bucket of h's index of db's staging generation, for base (the
// store db is held from: genIndexes.of), as strictServe would from a read.
// served nil and retry false is no answer here: there is no index, the store
// does not tell whose a recording is (integrations.TestOwner: every store
// that serves under the switch does), or the call is a miss or a stateful
// walk's miss, which a read decides (and names the closest recording of:
// strictServe).
//
// The recordings that declare variables (strictLook.variables) go through
// the variable pass first, as matchCascade's read does: a hit is served as
// there, and an answered stateful walk is the read's to report (no answer
// here). A call no recording with variables answers goes on to the strict
// pass's bucket, which a call whose variables did not hold in the recording
// it fit may still find (exactOnly's comparison). scope is read before the
// index, as matchCascade reads it before the pool.
//
// retry is true when another connection took the recording first, or a
// variable's bind met another's; the caller then reads the store. In the
// exact view's verify mode the fits found through the index, and the
// recordings the variable pass read, are compared with those of a read while
// the generation holds, and a difference panics.
func (h *HTTP) strictIndexed(ctx context.Context, input *req, db, base integrations.MockMemDb, n strictNoise, headerNoise, userBodyNoise map[string][]string, urlNoise []string, statefulMocks bool) (served *models.Mock, retry bool, err error) {
	var end func()
	defer func() {
		if end != nil {
			end()
		}
	}()
	_, served, retry, _, _, err = h.strictIndexedAdmit(ctx, input, db, base, n, headerNoise, userBodyNoise, urlNoise, statefulMocks, false, &end)
	return served, retry, err
}

func (h *HTTP) strictIndexedAdmit(ctx context.Context, input *req, db, base integrations.MockMemDb, n strictNoise, headerNoise, userBodyNoise map[string][]string, urlNoise []string, statefulMocks, mayAdmit bool, endTurn *func()) (outCtx context.Context, served *models.Mock, retry bool, noFitsGen uint64, noConsumedGen uint64, err error) {
	outCtx = ctx
	owner, tells := db.(integrations.TestOwner)
	if !tells {
		return outCtx, nil, false, 0, 0, nil
	}
	hasTurn := func() bool { return endTurn != nil && *endTurn != nil }
	setTurn := func(turn context.Context, end func()) {
		ctx, outCtx = turn, turn
		if endTurn != nil {
			*endTurn = end
		}
	}
	if mayAdmit && !hasTurn() && int64(len(input.body)) > heavyCallBytes {
		turn, end, aErr := admit(ctx, input.client, int64(len(input.body)))
		if aErr != nil {
			return outCtx, nil, false, 0, 0, aErr
		}
		setTurn(turn, end)
	}
	scope := readVarScope(db)
	sieve := newStrictSieve(input, n)
	envActive := envrewrite.Active(ctx)
	declaresSources := integrations.DeclaresSources(db)
	var (
		printComputed bool
		printSum      uint64
		printOK       bool
	)
	livePrintFn := func() (uint64, bool) {
		if envActive {
			return 0, false
		}
		if !printComputed {
			if !n.body.Empty() || declaresSources {
				printSum, printOK = 0, false
			} else {
				printSum, printOK = input.cachedPlainBodyPrint()
			}
			printComputed = true
		}
		return printSum, printOK
	}
	if !h.verifying() && !envActive {
		if sr, hasSR := db.(integrations.SharedReads); hasSR && !integrations.SharedHasVariables(db) {
			sharedCached := h.strictIx.shared.hasCached(base, db, urlNoiseKey(n.url), sharedKey)
			nextCtx, served, retry, fErr := h.tryStrictOwnedFast(ctx, input, db, base, sr, owner.OwnedByOpenTest, sieve, n, envActive, declaresSources, livePrintFn, statefulMocks, mayAdmit, sharedCached, hasTurn, setTurn)
			ctx = nextCtx
			if fErr != nil || retry || served != nil {
				return outCtx, served, retry, 0, 0, fErr
			}
		}
	}
	look, ok, err := h.strictIx.of(ctx, base, db, n, sieve, input, envActive, declaresSources, livePrintFn)
	if err != nil || !ok {
		return outCtx, nil, false, 0, 0, err
	}
	own := owner.OwnedByOpenTest
	ctx = context.WithValue(ctx, ownedKey{}, own)
	mockSpent, spent := mockSpentOf(db), spentReaderOf(db)
	withVars := look.variables(mockSpent, spent)
	if h.verifying() {
		if err := verifyIndexedVariables(db, look.gen, withVars); err != nil {
			return outCtx, nil, false, 0, 0, err
		}
	}
	if len(withVars) > 0 {
		if mayAdmit && !hasTurn() {
			if weight := int64(len(input.body)) + recordedBytes(withVars, models.Method(input.method)); weight > heavyCallBytes {
				turn, end, aErr := admit(ctx, input.client, weight)
				if aErr != nil {
					return outCtx, nil, false, 0, 0, aErr
				}
				setTurn(turn, end)
			}
		}
		// A recording that fits the call but whose variables do not hold
		// (the pass's problem) leaves the call to the strict pass alone, as
		// exactOnly does after a read: the bucket below is that comparison.
		hits, _, err := h.variablePass(ctx, input, withVars, scope, headerNoise, userBodyNoise, urlNoise)
		if err != nil {
			return outCtx, nil, false, 0, 0, err
		}
		if len(hits) > 0 {
			if hasURLRedaction() {
				var varMinSlots int
				hits, _, varMinSlots = filterVariableHitsByRedactedURL(input, hits, n.url)
				if varMinSlots > 0 {
					// Fall back to whole-pool variableStage so lower-slot plain
					// mocks can preempt and ambiguous redacted hits fail closed.
					return outCtx, nil, false, 0, 0, nil
				}
			}
			liveDest := liveDestination(ctx, input)
			hits, rollbackLogin, emitLoginNotice := h.rankLoginHeaderVarHits(ctx, input, liveDest, hits, db, n)
			baseMember := h.variableMember(ctx, input, scope, headerNoise, userBodyNoise, urlNoise)
			hit, commitCursor, answered := h.pickRankedVarHit(hits, own, db, statefulMocks, n, baseMember)
			if answered != nil {
				if rollbackLogin != nil {
					rollbackLogin()
				}
				return outCtx, nil, false, 0, 0, nil
			}
			// The indexed look read no pool: the debug line of a bind
			// reads the store's (storePlaces).
			served, problem, retry, err := h.serveVariables(ctx, hit, db, func() redactedPlaces {
				return storePlaces(db, hit.mock, input.url.EscapedPath())
			})
			if err != nil || retry || problem != nil {
				if rollbackLogin != nil {
					rollbackLogin()
				}
				return outCtx, nil, retry, 0, 0, err
			}
			if commitCursor != nil {
				commitCursor()
			}
			if emitLoginNotice != nil {
				emitLoginNotice(served)
			}
			return outCtx, served, false, 0, 0, nil
		}
	}
	live := liveDestination(ctx, input)
	verifying := h.verifying()
	if !verifying && !envActive &&
		(own == nil || look.shared) && len(look.owned) == 0 && look.singleOwned == nil &&
		len(look.ix.wild[sieve.method]) == 0 && integrations.StartupCutoffOf(db).IsZero() {
		if _, exactSeq := integrations.SequenceViewOf(db); !exactSeq {
			pk := sieve.method + " " + sieve.masked
			if pos := look.ix.byPath[pk]; len(pos) > 16 && look.ix.isUniformPlainBucket(pk) {
				first := look.ix.entries[pos[0]]
				nNoAbsent := n
				nNoAbsent.absent = nil
				nNoAbsent.absentVerdict = nil
				nNoAbsent.absentNames = nil
				nNoAbsent.absentBucket = models.RequestHeaderAbsentNoise{}
				if (own == nil || !own(first)) &&
					int64(len(input.body))+int64(len(recordedBody(first.Spec.HTTPReq))) <= heavyCallBytes &&
					strictFitsMock(ctx, input, live, first, nNoAbsent) {
					if n.noiseEngine != nil && !hasExactHostAndLoginFit([]*models.Mock{first}, input, live, n) {
						return outCtx, nil, false, 0, 0, nil
					}
					var cs integrations.MockCursor
					if statefulMocks && first.TestModeInfo.Consume == models.ConsumeCursorSaturate {
						if bg, s12 := integrations.BackgroundCursorOf(db); s12 && own != nil {
							cs = bg
						} else if c, ok := db.(integrations.MockCursor); ok {
							cs = c
						}
					}
					if picked, _ := look.ix.pickUniformPlain(pk, db, cs, own, mockSpent, spent); picked != nil {
						strictVisits.Add(1)
						served, answered, retry, err := h.strictServeFitsMode(ctx, input, live, []*models.Mock{picked}, own, db, n, statefulMocks, true)
						if answered != nil {
							return outCtx, nil, false, 0, 0, err
						}
						return outCtx, served, retry, 0, 0, err
					}
				}
			}
		}
	}
	cands, spentSeen, err := look.candidates(ctx, sieve, input, n, envActive, declaresSources, livePrintFn, mockSpent, spent)
	if err != nil {
		return outCtx, nil, false, 0, 0, err
	}
	if mayAdmit && !hasTurn() && len(cands) > 0 {
		if weight := int64(len(input.body)) + recordedBytes(cands, models.Method(input.method)); weight > heavyCallBytes {
			turn, end, aErr := admit(ctx, input.client, weight)
			if aErr != nil {
				return outCtx, nil, false, 0, 0, aErr
			}
			setTurn(turn, end)
		}
	}
	strictVisits.Add(int64(len(cands)))
	var fits []*models.Mock
	const largeStreamPruneBytes = 64 << 10
	var (
		firstFit        *models.Mock
		firstFitOwn     bool
		firstFitSame    bool
		firstFitCan     bool
		uniformHit      bool
		markExcusedSeen int
		unmaskedNReady  bool
		unmaskedNCache  strictNoise
	)
	if !verifying && !envActive && n.absent == nil && n.absentNames == nil && (own == nil || look.shared) &&
		len(cands) > 16 && len(look.owned) == 0 && look.singleOwned == nil && len(look.ix.wild[sieve.method]) == 0 &&
		look.ix.isUniformPlainBucket(sieve.method+" "+sieve.masked) {
		if strictFitsMock(ctx, input, live, cands[0], n) {
			fits = cands
			uniformHit = true
		}
		cands = nil
	}
	if !verifying && !envActive && len(cands) > 16 && !n.body.Empty() && len(input.body) > 0 {
		if userMask, _, bareKeys, maskOK := buildUserBodyNoiseMask(n); maskOK && userMask != nil && jsonBodyFlatExactKeys(input.body, bareKeys) {
			if liveMaskedSum, liveOK := streamBodyPrintMasked(input.body, userMask); liveOK {
				filtered := cands[:0]
				for _, m := range cands {
					r := m.Spec.HTTPReq
					if r != nil && !r.BodyUndecoded && !httpMockHasRequestNoise(m) && len(m.Spec.ReqBodyNoise) == 0 && !bodyClock(m.Spec.Clocks) {
						mt := mediaTypeKey(headerValue(r.Header, "Content-Type"))
						if mt != "application/x-www-form-urlencoded" && !strings.HasPrefix(mt, "multipart/") {
							recBytes := recordedBody(r)
							if jsonBodyFlatExactKeys(recBytes, bareKeys) {
								if rSum, rOK := streamBodyPrintMasked(recBytes, userMask); rOK && rSum != liveMaskedSum {
									continue
								}
							}
						}
					}
					filtered = append(filtered, m)
				}
				cands = filtered
			}
		}
	}
	for _, m := range cands {
		if ctx.Err() != nil {
			return outCtx, nil, false, 0, 0, ctx.Err()
		}
		// Fast dedup: when we already found an open-test-owned non-cursor fit
		// firstFit and a later candidate is also owned by the open test with
		// the exact same destination, URL, body, and headers (with no extra
		// noise/clocks), it has identical rank and a later index so it can
		// never outrank firstFit in strictServeFits (never runs for unowned
		// candidates, preserving preferLatestStartupBoot).
		if firstFitCan && firstFitOwn && m != nil && m.Spec.HTTPReq != nil &&
			m.TestModeInfo.Consume != models.ConsumeCursorSaturate &&
			!httpMockHasRequestNoise(m) && len(m.Spec.Clocks) == 0 && len(m.Spec.ReqBodyNoise) == 0 &&
			own != nil && own(m) &&
			sameRecordedHTTPPlainRequest(firstFit, m) {
			continue
		}
		// On a large body or multi-entry same-route bucket where raw bytes
		// differ, skip full JSON DOM decoding when cached canonical streaming
		// body prints already prove the bodies cannot match (no noise, clocks,
		// redaction, or envrewrite).
		if !envActive && (len(input.body) >= largeStreamPruneBytes || len(cands) > 16) && len(input.body) > 0 && m.Spec.HTTPReq != nil && !bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body) {
			if bSum, ok := livePrintFn(); ok {
				if rSum, rOK := recordedPlainPrint(m); rOK && rSum != bSum {
					continue
				}
				if mask, rSum, rOK := recordedStrictMaskedPrint(m); rOK {
					if mask == nil {
						if rSum != bSum {
							continue
						}
					} else if mSum, mOK := input.cachedMaskedBodyPrint(mask); mOK && mSum != rSum {
						continue
					}
				}
			}
		}
		if !verifying && mayAdmit && !isDryMatch(ctx) && !n.noiseStrict && !envActive && len(cands) > 16 &&
			markExcusedSeen >= 2 && hasAnyNoiseMarks(m, n) &&
			len(input.body) > 0 && m != nil && m.Spec.HTTPReq != nil &&
			!bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body) {
			if bSum, ok := livePrintFn(); ok {
				if rSum, rOK := streamBodyPrint(recordedBody(m.Spec.HTTPReq), nil, false); rOK && rSum != bSum {
					continue
				}
			}
		}
		if strictFitsMock(ctx, input, live, m, n) {
			fits = append(fits, m)
			if !verifying && mayAdmit && !isDryMatch(ctx) && !n.noiseStrict && !envActive && len(cands) > 16 &&
				markExcusedSeen < 2 && hasAnyNoiseMarks(m, n) {
				if !unmaskedNReady {
					unmaskedNCache = unmaskedStrictNoise(n)
					unmaskedNReady = true
				}
				if !strictFitsMock(ctx, input, live, m, unmaskedNCache) {
					markExcusedSeen++
				}
			}
			if !verifying && firstFit == nil && m != nil && m.Spec.HTTPReq != nil {
				firstFit = m
				firstFitOwn = own != nil && own(m)
				firstFitSame = sameDestination(live, recordedDestination(m))
				firstFitCan = firstFitOwn && m.TestModeInfo.Consume != models.ConsumeCursorSaturate &&
					!httpMockHasRequestNoise(m) && len(m.Spec.Clocks) == 0 && len(m.Spec.ReqBodyNoise) == 0
				// Unbeatable fit: open test's own, same host, non-cursor, non-redacted
				// URL, and bidirectional exact header match (no missing, changed, or
				// extra live headers including login/non-meaning headers) ->
				// no later candidate can outrank firstFit.
				if firstFitCan && firstFitSame && !pathHasRedactedSegment(m) && !mockMayHaveMaskedURL(m) && headersExactBidirectional(input.header, m.Spec.HTTPReq.Header, n) {
					break
				}
			}
		}
	}
	if h.verifying() {
		if err := verifyStrictIndexed(ctx, input, live, db, look.gen, fits, n); err != nil {
			return outCtx, nil, false, 0, 0, err
		}
	}
	if len(fits) == 0 {
		if !verifying && !isDryMatch(ctx) && !envActive && !n.noiseStrict && !hasGlobalNoiseMarkings(n) && (n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled()) && len(withVars) == 0 {
			if dynServed, dynRetry, dynErr := h.strictIndexedDynamicOrBinaryFast(ctx, input, live, db, look, sieve, own, n, statefulMocks, mockSpent, spent); dynErr != nil {
				return outCtx, nil, false, 0, 0, dynErr
			} else if dynRetry {
				return outCtx, nil, true, 0, 0, nil
			} else if dynServed != nil {
				return outCtx, dynServed, false, 0, 0, nil
			}
		}
		if len(withVars) == 0 && !envActive && integrations.KeptGeneration(look.gen) {
			noFitsGen = look.gen
			if !look.shared && !spentSeen {
				noConsumedGen = look.gen
			}
		}
		return outCtx, nil, false, noFitsGen, noConsumedGen, nil
	}
	singleMarkedFast := false
	if !isDryMatch(ctx) && !n.noiseStrict && !envActive {
		hasMarkedFit := false
		for _, fm := range fits {
			if hasAnyNoiseMarks(fm, n) {
				hasMarkedFit = true
				break
			}
		}
		if hasMarkedFit {
			unmaskedN := unmaskedStrictNoise(n)
			trueExact := make([]*models.Mock, 0, len(fits))
			for _, fm := range fits {
				if !hasAnyNoiseMarks(fm, n) || strictFitsMock(ctx, input, live, fm, unmaskedN) {
					trueExact = append(trueExact, fm)
				}
			}
			var ownMarkedFits []*models.Mock
			if len(trueExact) > 0 && own != nil {
				hasOwnExact := false
				for _, te := range trueExact {
					if own(te) {
						hasOwnExact = true
						break
					}
				}
				if !hasOwnExact {
					for _, fm := range fits {
						if own(fm) && !fm.TestModeInfo.Concurrent &&
							(len(fm.Spec.ReqBodyNoise) == 0 || strictFitsMock(ctx, input, live, mockWithoutReqBodyNoise(fm), n)) {
							ownMarkedFits = append(ownMarkedFits, fm)
						}
					}
				}
			}
			if len(ownMarkedFits) > 0 {
				fits = ownMarkedFits
			} else if len(trueExact) == 0 {
				// Fast O(1) preservation for large buckets (>16) where the
				// masked-body index already found a single distinct non-concurrent
				// recording differing on a single learned body field with zero
				// exact matches in the bucket.
				uniqueFit := fits[0] != nil
				for _, fm := range fits[1:] {
					if fm != fits[0] && (fm == nil || fm.Name == "" || fm.Name != fits[0].Name) {
						uniqueFit = false
						break
					}
				}
				pk := sieve.method + " " + sieve.masked
				canFastSingle := uniqueFit &&
					!fits[0].TestModeInfo.Concurrent &&
					len(fits[0].Spec.ReqBodyNoise) == 1 &&
					!httpMockHasRequestNoise(fits[0]) &&
					!hasGlobalNoiseMarkings(n) &&
					((look.ownedIx != nil && len(look.ownedIx.byKey[pk]) > 16) ||
						len(look.owned) > 16 ||
						(look.ix != nil && len(look.ix.byPath[pk]) > 16))
				if canFastSingle {
					poolForRule5 := look.owned
					if len(poolForRule5) == 0 && look.ix != nil {
						poolForRule5 = look.ix.entries
					} else if len(poolForRule5) > 0 && look.ix != nil && len(look.ix.entries) > 0 {
						combined := make([]*models.Mock, 0, len(poolForRule5)+len(look.ix.entries))
						combined = append(combined, poolForRule5...)
						combined = append(combined, look.ix.entries...)
						poolForRule5 = combined
					}
					singleMarkedFast = h.learnedMarkSingleFitAllowed(ctx, input, live, fits[0], poolForRule5, db, n)
				}
				if mayAdmit && !singleMarkedFast {
					// All fits relied on noise marks; fall through to ONE-DOOR
					// ranking in strictServeKnown -> strictDynamicValServe so
					// marked and unmarked recordings compete by fewest diffs.
					return outCtx, nil, false, 0, 0, nil
				}
			} else {
				fits = trueExact
			}
		}
	}
	if n.noiseEngine != nil && !hasExactHostAndLoginFit(fits, input, live, n) {
		// Under --mock-noise-detection, a previously learned reusable session mock
		// for another user or host can satisfy strictFitsMock while the live
		// caller's own unlearned recording needs noise detection. Fall through to
		// strictServeKnown so same-host / exact-login noise-detect fits outrank it.
		return outCtx, nil, false, 0, 0, nil
	}
	if !singleMarkedFast && !isDryMatch(ctx) && !n.noiseStrict && requestHasClockDateOrTime(input) && clockMovedFromFits(fits, db) {
		// When fits[0] is still unserved and stands ahead of every other
		// unserved recording on this route, no earlier unserved same-distance
		// recording can beat it, so serve it in O(1) without leaving the index.
		// Skip this shortcut whenever the URL path itself carries a date (e.g.
		// GET /v1/2026-12-23 or /v1/2026/12/24), because an earlier unserved
		// same-distance recording lives in another exact-path bucket.
		earliestUnserved := false
		if eq := fits[0]; eq != nil && (input.url == nil || !urlPathHasClockDateOrTime(input.url.Path)) {
			servedTracker := servedInReplayFor(db)
			if servedTracker == nil || !servedTracker.wasServedInReplay(eq.Name) {
				pk := sieve.method + " " + sieve.masked
				var bucketEntries []*models.Mock
				var bucketPos []int
				if look.shared && look.ownedIx != nil && len(look.ownedIx.byURL[sieve.method]) == 0 {
					bucketEntries = look.ownedAll
					bucketPos = look.ownedIx.byKey[pk]
				} else if !look.shared && look.ix != nil && len(look.ix.wild[sieve.method]) == 0 {
					bucketEntries = look.ix.entries
					bucketPos = look.ix.byPath[pk]
				}
				if len(bucketPos) > 0 {
					eqOwn := own != nil && own(eq)
					hasEarlierFree := false
					foundEq := false
					for _, p := range bucketPos {
						bm := bucketEntries[p]
						if bm == eq {
							foundEq = true
							break
						}
						if bm == nil || bm.Spec.HTTPReq == nil || hasVariables(bm) {
							continue
						}
						if mockSpent(bm.Name) || spent(bm) || (integrations.S12Background(db) && integrations.InBackground(db, bm.Name)) {
							continue
						}
						if eqOwn && own != nil && !own(bm) {
							continue
						}
						if servedTracker != nil && servedTracker.wasServedInReplay(bm.Name) {
							continue
						}
						hasEarlierFree = true
						break
					}
					if foundEq && !hasEarlierFree {
						earliestUnserved = true
					}
				}
			}
		}
		if !earliestUnserved {
			return outCtx, nil, false, 0, 0, nil
		}
	}
	served, answered, retry, err := h.strictServeFitsMode(ctx, input, live, fits, own, db, n, statefulMocks, uniformHit)
	if answered != nil {
		return outCtx, nil, false, 0, 0, err
	}
	return outCtx, served, retry, 0, 0, err
}

// tryStrictOwnedFast serves an open test's own exact HTTP recording directly
// from sr.OwnedRecordings before building a full SharedMocks strictIndex over
// outside-of-test recordings. It runs only when SharedMocks carries no
// Spec.Variables mocks, the shared index is not already cached, and the owned
// fits are non-cursor and have zero redacted URL slots so no shared recording
// can outrank or invalidate them. On any miss or ambiguity it returns
// (nil, false, nil) so strictIndexedAdmit falls through unchanged.
func (h *HTTP) tryStrictOwnedFast(
	ctx context.Context,
	input *req,
	db, base integrations.MockMemDb,
	sr integrations.SharedReads,
	own func(*models.Mock) bool,
	sieve strictSieve,
	n strictNoise,
	envActive, declaresSources bool,
	livePrintFn func() (uint64, bool),
	statefulMocks, mayAdmit, sharedCached bool,
	hasTurn func() bool,
	setTurn func(context.Context, func()),
) (context.Context, *models.Mock, bool, error) {
	view, owned, okOwned := sr.OwnedRecordings()
	if !okOwned || len(owned) == 0 {
		return ctx, nil, false, nil
	}
	var cands []*models.Mock
	if len(owned) == 1 {
		if sharedCached {
			return ctx, nil, false, nil
		}
		m := owned[0]
		if m == nil || m.Kind != models.HTTP || isOpenAtStop(m) || isExpectContinueRefused(m) || hasVariables(m) || m.Spec.HTTPReq == nil {
			return ctx, nil, false, nil
		}
		if learnsURL(m) {
			if string(m.Spec.HTTPReq.Method) != sieve.method {
				return ctx, nil, false, nil
			}
		} else if fastStrictKey(m, n) != sieve.method+" "+sieve.masked {
			return ctx, nil, false, nil
		}
		var atBuf [1]int
		atBuf[0] = 0
		liveIdx, okLive := sr.OwnedUnansweredAt(view, atBuf[:1])
		if !okLive || len(liveIdx) == 0 {
			return ctx, nil, false, nil
		}
		cands = []*models.Mock{m}
	} else {
		url := urlNoiseKey(n.url)
		ownIx, curView, curOwned, ok := h.strictIx.owned.of(ctx, base, sr, url, func(o []*models.Mock) *strictOwned { return buildStrictOwned(o, n) })
		if !ok {
			if err := ctx.Err(); err != nil {
				return ctx, nil, false, err
			}
			return ctx, nil, false, nil
		}
		at, stable, err := ownIx.atBodyWithStability(ctx, sieve, curOwned, input, n, envActive, declaresSources, livePrintFn)
		if err != nil || len(at) == 0 {
			return ctx, nil, false, err
		}
		if !httpCompareBypassFastPaths.Load() &&
			len(at) > 1 &&
			len(ownIx.vars) == 0 &&
			len(ownIx.byURL[sieve.method]) == 0 &&
			!isDryMatch(ctx) &&
			(n.noiseStrict || !requestHasClockDateOrTime(input)) {
			nextCtx, served, retry, handled, pErr := h.tryPickOwnedExactUnbeatable(
				ctx, input, db, sr, ownIx, curView, curOwned, at, stable, own, n, statefulMocks, mayAdmit, hasTurn, setTurn,
			)
			ctx = nextCtx
			if handled {
				return ctx, served, retry, pErr
			}
		}
		if sharedCached {
			return ctx, nil, false, nil
		}
		liveIdx, okLive := sr.OwnedUnansweredAt(curView, at)
		if !okLive || len(liveIdx) == 0 {
			return ctx, nil, false, nil
		}
		cands = make([]*models.Mock, 0, len(liveIdx))
		for _, p := range liveIdx {
			m := curOwned[p]
			if hasVariables(m) {
				return ctx, nil, false, nil
			}
			cands = append(cands, m)
		}
	}
	spent := spentReaderOf(db)
	live := liveDestination(ctx, input)
	ctx = context.WithValue(ctx, ownedKey{}, own)
	if mayAdmit && !hasTurn() {
		if weight := int64(len(input.body)) + recordedBytes(cands, models.Method(input.method)); weight > heavyCallBytes {
			turn, end, aErr := admit(ctx, input.client, weight)
			if aErr != nil {
				return ctx, nil, false, aErr
			}
			setTurn(turn, end)
			ctx = context.WithValue(turn, ownedKey{}, own)
		}
	}
	redacting := hasURLRedaction()
	var fits []*models.Mock
	for _, m := range cands {
		if spent(m) {
			continue
		}
		if own == nil || !own(m) {
			return ctx, nil, false, nil
		}
		if m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			return ctx, nil, false, nil
		}
		if hasAnyNoiseMarks(m, n) {
			return ctx, nil, false, nil
		}
		if !strictFitsMock(ctx, input, live, m, n) {
			continue
		}
		if redacting && (pathHasRedactedSegment(m) || mockMayHaveMaskedURL(m)) {
			return ctx, nil, false, nil
		}
		fits = append(fits, m)
	}
	if len(fits) == 0 {
		return ctx, nil, false, nil
	}
	if n.noiseEngine != nil && !hasExactHostAndLoginFit(fits, input, live, n) {
		return ctx, nil, false, nil
	}
	if !isDryMatch(ctx) && !n.noiseStrict && requestHasClockDateOrTime(input) && clockMovedFromFits(fits, db) {
		return ctx, nil, false, nil
	}
	strictVisits.Add(int64(len(cands)))
	served, answered, retry, err := h.strictServeFitsMode(ctx, input, live, fits, own, db, n, statefulMocks, false)
	if err != nil || retry {
		return ctx, nil, retry, err
	}
	if served != nil {
		return ctx, served, false, nil
	}
	if answered != nil {
		return ctx, nil, false, nil
	}
	return ctx, nil, false, nil
}

// testAfterOwnedExactPeek and testBeforeOwnedExactClaim are optional test-only
// synchronization hooks so concurrency tests can deterministically exercise
// concurrent callers both between peek and fit check and before claim.
var (
	testAfterOwnedExactPeek   atomic.Pointer[func(pos int)]
	testBeforeOwnedExactClaim atomic.Pointer[func(pos int)]
	ownedExactFastHits        atomic.Int64
)

// ownedExactHeaderRankUnbeatable reports whether cand satisfies the unbeatable
// first-fit header-ranking condition of strict_header_rule.go:282 (same host,
// zero login diffs, exact login match when live carries any login wall header,
// and zero changed ordinary headers -- or uniformHeaders==true when every
// recording in the bucket carries identical headers so all candidates tie on
// ordinary-header ranking and the first unused one wins).
func ownedExactHeaderRankUnbeatable(input *req, live destination, cand *models.Mock, n strictNoise, uniformHeaders bool) bool {
	if cand == nil || cand.Spec.HTTPReq == nil {
		return false
	}
	if singleFitNoHeaderRankWork(input.header, cand.Spec.HTTPReq.Header, n) {
		return true
	}
	liveH := buildLiveHeaderLower(input.header)
	c0 := headerRankCandidateFor(live, liveH, cand, true, n)
	liveHasLogin := false
	for lk := range liveH {
		if models.IsLoginWallHeader(lk) {
			liveHasLogin = true
			break
		}
	}
	if c0.HostChanged || len(c0.LoginDiffs) != 0 || (liveHasLogin && len(c0.LoginExact) == 0) {
		return false
	}
	return c0.ChangedValueCount == 0 || uniformHeaders
}

// tryPickOwnedExactUnbeatable claims the first unbeatable, unused, zero-noise,
// same-host, exact-header, exact-login recording owned by the open test in O(1)
// using strictOwned's per-slice monotonic cursor and post-fit in-flight claim.
// Callers peek without blocking others, run all fit and header-ranking guards
// first, and only then atomically mark ownedInFlight so a non-matching caller
// never blocks or causes another caller to skip its own earlier recording.
// Lost claims retry the next index in place instead of poisoning matchCascade's
// reread flag. Any non-trivial candidate declines (handled=false) to the full
// path unchanged.
func (h *HTTP) tryPickOwnedExactUnbeatable(
	ctx context.Context,
	input *req,
	db integrations.MockMemDb,
	sr integrations.SharedReads,
	ownIx *strictOwned,
	curView uint64,
	curOwned []*models.Mock,
	at []int,
	stable bool,
	own func(*models.Mock) bool,
	n strictNoise,
	statefulMocks, mayAdmit bool,
	hasTurn func() bool,
	setTurn func(context.Context, func()),
) (outCtx context.Context, served *models.Mock, retry bool, handled bool, err error) {
	outCtx = ctx
	if own == nil || len(at) == 0 {
		return outCtx, nil, false, false, nil
	}
	mockSpent, spent := mockSpentOf(db), spentReaderOf(db)
	live := liveDestination(ctx, input)
	ctx = context.WithValue(ctx, ownedKey{}, own)
	nNoAbsent := n
	nNoAbsent.absent = nil
	nNoAbsent.absentVerdict = nil
	nNoAbsent.absentNames = nil
	nNoAbsent.absentBucket = models.RequestHeaderAbsentNoise{}
	hasAbsent := n.absent != nil || n.absentNames != nil
	redacting := hasURLRedaction()
	startupCutoff := integrations.StartupCutoffOf(db)
	ck := ownedSliceKey{first: &at[0], length: len(at)}
	var stagingGen uint64
	if sg, ok := db.(integrations.StagingGenerations); ok {
		stagingGen = sg.StagingGeneration()
	}
	uniformHeaders := ownIx.hasUniformHeaders(ck, stable, at, curOwned)

	const (
		maxMismatches = 8
		maxClaimRetry = 32
	)
	scanIdx := 0
	mismatches := 0
	retries := 0
	skippedMismatch := false
	skippedBusy := false
	var startEpoch uint64
	epochPinned := false

	for scanIdx < len(at) {
		if ctx.Err() != nil {
			return outCtx, nil, false, true, ctx.Err()
		}
		candIdx, candPos, candMock, busy, epoch, ok := ownIx.peekNextOwnedExact(
			ck, stable, stagingGen, at, curOwned, scanIdx, !skippedMismatch && !skippedBusy, mockSpent, spent,
		)
		if !epochPinned {
			startEpoch = epoch
			epochPinned = true
		}
		if busy {
			skippedBusy = true
		}
		if !ok {
			return outCtx, nil, false, false, nil
		}
		if hook := testAfterOwnedExactPeek.Load(); hook != nil && *hook != nil {
			(*hook)(candPos)
		}
		// Single-index check in curView: O(1) without allocating or scanning all N.
		liveIdx, okLive := sr.OwnedUnansweredAt(curView, at[candIdx:candIdx+1])
		if !okLive {
			return outCtx, nil, false, false, nil
		}
		if len(liveIdx) == 0 {
			scanIdx = candIdx + 1
			continue
		}
		if hasVariables(candMock) ||
			candMock.TestModeInfo.Consume == models.ConsumeCursorSaturate ||
			!own(candMock) ||
			hasAnyNoiseMarks(candMock, n) {
			return outCtx, nil, false, false, nil
		}
		if mayAdmit && !hasTurn() {
			if weight := int64(len(input.body)) + int64(len(recordedBody(candMock.Spec.HTTPReq))); weight > heavyCallBytes {
				turn, end, aErr := admit(ctx, input.client, weight)
				if aErr != nil {
					return outCtx, nil, false, true, aErr
				}
				setTurn(turn, end)
				outCtx = turn
				ctx = context.WithValue(turn, ownedKey{}, own)
			}
		}
		if !strictFitsMock(ctx, input, live, candMock, nNoAbsent) {
			// If this earlier recording would match via absent-header excusal,
			// preserve recorded order by falling back to the full path.
			if hasAbsent && strictFitsMock(ctx, input, live, candMock, n) {
				return outCtx, nil, false, false, nil
			}
			skippedMismatch = true
			mismatches++
			if mismatches >= maxMismatches {
				return outCtx, nil, false, false, nil
			}
			scanIdx = candIdx + 1
			continue
		}
		if !sameDestination(live, recordedDestination(candMock)) ||
			len(loginHeaderDiffsFor(input, candMock, n)) > 0 ||
			!ownedExactHeaderRankUnbeatable(input, live, candMock, n, uniformHeaders) ||
			(n.noiseEngine != nil && !hasExactHostAndLoginFit([]*models.Mock{candMock}, input, live, n)) ||
			(!startupCutoff.IsZero() && candMock.Spec.Metadata[models.BootEpochMetadataKey] != "") ||
			(redacting && (pathHasRedactedSegment(candMock) || mockMayHaveMaskedURL(candMock))) {
			return outCtx, nil, false, false, nil
		}
		if !integrations.CanStopExactWalk(integrations.ExactWalkStopInput{
			ExactMatch:            true,
			Unused:                true,
			BestScope:             true,
			RecordedOrder:         true,
			LoginSatisfied:        true,
			ConnectionSatisfied:   true,
			WholeWalkRequired:     httpCompareBypassFastPaths.Load(),
			LaterTieBreakerActive: false,
		}) {
			return outCtx, nil, false, false, nil
		}
		if hook := testBeforeOwnedExactClaim.Load(); hook != nil && *hook != nil {
			(*hook)(candPos)
		}
		claimed, epochChanged := ownIx.claimOwnedInFlight(candPos, skippedBusy, startEpoch, candMock, mockSpent, spent)
		if epochChanged {
			return outCtx, nil, false, false, nil
		}
		if !claimed {
			skippedBusy = true
			scanIdx = candIdx + 1
			continue
		}
		strictVisits.Add(1)
		sv, answered, claimRetry, sErr := h.strictServeFitsMode(ctx, input, live, []*models.Mock{candMock}, own, db, n, statefulMocks, false)
		if sErr != nil {
			ownIx.releaseOwnedExact(ck, stable, stagingGen, candIdx, candPos, false, false, true)
			return outCtx, nil, false, true, sErr
		}
		if sv != nil {
			ownedExactFastHits.Add(1)
			ownIx.releaseOwnedExact(ck, stable, stagingGen, candIdx, candPos, !skippedMismatch && !skippedBusy, true, false)
			return outCtx, sv, false, true, nil
		}
		if claimRetry {
			stillUnused := !mockSpent(candMock.Name) && !spent(candMock)
			if stillUnused {
				if rem, okRem := sr.OwnedUnansweredAt(curView, at[candIdx:candIdx+1]); !okRem || len(rem) == 0 {
					stillUnused = false
				}
			}
			ownIx.releaseOwnedExact(ck, stable, stagingGen, candIdx, candPos, false, false, stillUnused)
			retries++
			if retries < maxClaimRetry && !stillUnused {
				if skippedBusy && ownIx.releaseEpoch() != startEpoch {
					return outCtx, nil, false, false, nil
				}
				skippedBusy = true
				scanIdx = candIdx + 1
				continue
			}
			return outCtx, nil, true, true, nil
		}
		ownIx.releaseOwnedExact(ck, stable, stagingGen, candIdx, candPos, false, false, true)
		if answered != nil {
			return outCtx, nil, false, false, nil
		}
		return outCtx, nil, false, false, nil
	}
	return outCtx, nil, false, false, nil
}

// sameRecordedHTTPPlainRequest reports whether a and b have identical
// destination, method, URL, body bytes, and header map entries (zero
// allocations).
func sameRecordedHTTPPlainRequest(a, b *models.Mock) bool {
	if a == b {
		return true
	}
	if !sameDestination(recordedDestination(a), recordedDestination(b)) {
		return false
	}
	ra, rb := a.Spec.HTTPReq, b.Spec.HTTPReq
	if ra == nil || rb == nil || ra.Method != rb.Method || ra.URL != rb.URL {
		return false
	}
	if !bytes.Equal(recordedBody(ra), recordedBody(rb)) {
		return false
	}
	if len(ra.Header) != len(rb.Header) {
		return false
	}
	for k, va := range ra.Header {
		if vb, ok := rb.Header[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

// headersExactBidirectional reports whether rec and live have identical values
// for EVERY ranking/login/meaning header in BOTH directions (no changed
// recorded header AND no extra live header such as Authorization or X-Tenant
// absent from rec). Zero allocations.
func headersExactBidirectional(live nethttp.Header, rec map[string]string, n strictNoise) bool {
	for k, rv := range rec {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || isNonRankingHeader(lk) {
			continue
		}
		lvs := live.Values(k)
		if len(lvs) != 1 || lvs[0] != rv {
			return false
		}
	}
	for k, lvs := range live {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || isNonRankingHeader(lk) {
			continue
		}
		if len(lvs) != 1 {
			return false
		}
		rv, ok := rec[k]
		if !ok {
			found := false
			for rk, v := range rec {
				if strings.EqualFold(rk, k) {
					rv, found = v, true
					break
				}
			}
			if !found {
				return false
			}
		}
		if rv != lvs[0] {
			return false
		}
	}
	return true
}

// verifyIndexedVariables compares the recordings the variable pass reads for
// a call through an indexed read of staging generation gen (withVars) with
// those it reads from a read's pool (splitVariableMocks), both less what the
// store reports spent after the read (strictUnspentOnce), while gen still holds,
// and panics on a difference.
func verifyIndexedVariables(db integrations.MockMemDb, gen uint64, withVars []*models.Mock) error {
	_, _, pool, err := strictPool(db)
	if err != nil {
		return err
	}
	read, _ := splitVariableMocks(pool)
	unspent := strictUnspentOnce(db)
	got, want := unspent(withVars), unspent(read)
	if again, _ := integrations.StagingGenerationOf(db, models.HTTP); again != gen {
		return nil
	}
	if !slices.Equal(got, want) {
		panic(fmt.Sprintf("exact view verify: indexed variable recordings: indexed %v, read %v", strictNames(got), strictNames(want)))
	}
	return nil
}

// verifyStrictIndexed compares the fits a strict call found through an
// indexed read of staging generation gen with those of a read's whole pool
// (strictCompare), both less what the store reports spent after the read
// (strictUnspentOnce), while gen still holds (a test's open or close moves it),
// and panics on a difference.
func verifyStrictIndexed(ctx context.Context, input *req, live destination, db integrations.MockMemDb, gen uint64, fits []*models.Mock, n strictNoise) error {
	_, _, pool, err := strictPool(db)
	if err != nil {
		return err
	}
	_, pool = splitVariableMocks(pool)
	all, _, err := strictCompare(ctx, input, live, pool, n)
	if err != nil {
		return err
	}
	unspent := strictUnspentOnce(db)
	got, want := unspent(fits), unspent(all)
	if again, _ := integrations.StagingGenerationOf(db, models.HTTP); again != gen {
		return nil
	}
	if !slices.EqualFunc(got, want, func(a, b *models.Mock) bool {
		return a == b || (a != nil && b != nil && a.Name != "" && a.Name == b.Name)
	}) {
		panic(fmt.Sprintf("exact view verify: indexed strict fits of %s %s: indexed %v, read %v", input.method, newStrictSieve(input, n).path, strictNames(got), strictNames(want)))
	}
	return nil
}

// strictUnspentOnce is unspentOnce of what the strict pass's reads drop: what
// db reports spent (MockSpent) and what a test kept for its repeats and is
// over with (integrations.SpentReader).
func strictUnspentOnce(db integrations.MockMemDb) func([]*models.Mock) []*models.Mock {
	mockSpent, spent := mockSpentOf(db), spentReaderOf(db)
	return unspentOnce(func(m *models.Mock) bool { return mockSpent(m.Name) || spent(m) })
}
