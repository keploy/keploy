package http

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

// learnIndex is the learn step's index of the HTTP recordings a store's
// reads gave at one staging generation (integrations.StagingGenerations):
// each recording learnedMatch's scope would place, in the scope's order (the
// per-test tier's, then the session tier's, each in recorded order), filed
// under its method and its path with keploy.yml's url noise masked. A
// recording a segment of whose path may be excused (a learned place of its
// URL, a read of the clock at one, or obfuscation noise: learnSieve.shapes)
// is filed under its method and its segment count too, since a call of
// another path may still be it. So a learned call reads the recordings that
// may be it, not the whole staged set: learnSieve passes no other.
//
// While the generation holds, the store's reads are what they were when it
// began, less the mocks MockSpent reports (a consume under exact serving), so
// the index, less those, is what the reads would give: the call's scope is
// built from it with the call's own account of whose each recording is and
// which answered, as from a read.
//
// While a test is open the index is of the shared part of its reads
// (integrations.SharedReads), kept across tests while its SharedGen holds: a
// test's open or close moves the staging generation but not what every
// test's view shows beside its own recordings (the protocol-phase ones, the
// worker scope, the background pool). The test's unanswered recordings,
// which lead each read, are read for each call beside it (learnLook).
type learnIndex struct {
	store   integrations.MockMemDb
	gen     uint64
	url     string
	urlPats []*regexp.Regexp
	entries []learnEntry
	// split: entries[:split] are the per-test read's, the rest the session
	// read's.
	split      int
	varPerTest []*models.Mock
	varSession []*models.Mock
	byPath     map[string][]int
	wild       map[string][]int
	allCur     map[string]*atomic.Int64
	wildCur    map[string]*atomic.Int64
	// bodies are buckets of byPath filed by their recordings' requests
	// (learnPlainPrint), each on the first call that reads it so.
	bodies *bodyFilings
}

// learnEntry is one recording of a learnIndex: its tier and its path as the
// learn step reads it (maskedPath).
type learnEntry struct {
	m       *models.Mock
	perTest bool
	masked  string
}

// learnIndexes keeps the last learnIndex an HTTP parser built (genIndexes):
// of a store's reads at one staging generation, and of the shared part of an
// open test's reads at one SharedGen (integrations.SharedReads).
type learnIndexes struct {
	genIndexes[*learnIndex]
	shared genIndexes[*learnIndex]
	// owned is the index of the open test's own recordings beside shared.
	owned ownedIndexes[*learnOwned]
	// skip caches whether the current exact test view holds any recording
	// with learned noise (ReqBodyNoise) or obfuscation noise (Mock.Noise),
	// so replay's learnedMatchOf skips building learn indexes and shapes
	// when no recording can possibly be served by it.
	skip learnedSkipCache
}

type learnedSharedSkipKey struct {
	store  integrations.MockMemDb
	shared integrations.SharedGen
}

type learnedOwnedSkipKey struct {
	store integrations.MockMemDb
	view  uint64
}

type learnedSkipCache struct {
	mu               sync.Mutex
	sharedKey        learnedSharedSkipKey
	hasShared        bool
	sharedHasLearned bool
	sharedHasNoise   bool
	ownedKey         learnedOwnedSkipKey
	hasOwned         bool
	ownedHasLearned  bool
	ownedHasNoise    bool
	hasSess          bool
	sessStore        integrations.MockMemDb
	sessRev          uint64
	sessKindRev      uint64
	sessEpoch        uint64
	sessSetGen       uint64
	sessHasLearned   bool
	sessHasNoise     bool
	hasPT            bool
	ptWinSig         <-chan struct{}
	ptHasLearned     bool
	ptHasNoise       bool
}

func (c *learnedSkipCache) release(store integrations.MockMemDb) {
	c.mu.Lock()
	if c.hasShared && (store == nil || c.sharedKey.store == store) {
		c.hasShared = false
		c.sharedKey = learnedSharedSkipKey{}
	}
	if c.hasOwned && (store == nil || c.ownedKey.store == store) {
		c.hasOwned = false
		c.ownedKey = learnedOwnedSkipKey{}
	}
	if c.hasSess && (store == nil || c.sessStore == store) {
		c.hasSess = false
		c.sessStore = nil
		c.sessRev = 0
		c.sessKindRev = 0
		c.hasPT = false
		c.ptWinSig = nil
	}
	c.mu.Unlock()
}

func (c *learnedSkipCache) noteCleanSessionUpdate(store integrations.MockMemDb, prevKindRev, nextKindRev uint64) {
	if store == nil || prevKindRev == nextKindRev {
		return
	}
	c.mu.Lock()
	if c.hasSess && c.sessStore == store && c.sessKindRev == prevKindRev {
		c.sessKindRev = nextKindRev
	}
	c.mu.Unlock()
}

type sessionRevisionByKindReader interface {
	SessionRevisionByKind(kind models.Kind) uint64
}

func mockNoiseTouchesURL(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil || len(m.Noise) == 0 {
		return false
	}
	rawURL := m.Spec.HTTPReq.URL
	if rawURL == "" {
		return false
	}
	for _, pat := range m.Noise {
		if pat != "" && strings.Contains(rawURL, pat) {
			return true
		}
	}
	return util.NewNoiseChecker(m.Noise).IsNoisyWithin(rawURL)
}

// mayHaveLearnedMatch reports whether db may hold any HTTP recording that
// learnedMatchOf could act on (carries Spec.ReqBodyNoise, or carries
// Mock.Noise while a URL redaction callback is active). For SharedReads
// stores the shared part is cached per (base, SharedGen) across test opens
// and the owned part is cached per (base, view), so replay skips
// learnedMatchOf in O(1) without re-reading SharedMocks on each test open.
func (h *HTTP) mayHaveLearnedMatch(db, base integrations.MockMemDb, learnMode bool) bool {
	if base == nil || reflect.ValueOf(base).Kind() != reflect.Pointer {
		return true
	}
	scan := func(ms []*models.Mock) (hasLearned, hasNoise bool) {
		for _, m := range ms {
			if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
				continue
			}
			if len(m.Spec.ReqBodyNoise) > 0 {
				hasLearned = true
			}
			if len(m.Noise) > 0 && mockNoiseTouchesURL(m) {
				hasNoise = true
			}
			if hasLearned && hasNoise {
				return true, true
			}
		}
		return hasLearned, hasNoise
	}
	scanNonExactGen := func() bool {
		if learnMode {
			return true
		}
		// OutsidePoolRevision(base, models.HTTP) advances on every SetMocks,
		// SetMocksWithWindow, SetKeptLearning, ResetForReplaySession, and
		// Close, and stays flat across replay UpdateUnFilteredMock /
		// MarkMockAsUsed calls when learnMode is false.
		sessRev, okRev := integrations.OutsidePoolRevision(base, models.HTTP)
		if !okRev || !integrations.KeptGeneration(sessRev) {
			return true
		}
		srKind, isMgr := base.(sessionRevisionByKindReader)
		if !isMgr {
			return true
		}
		sessKindRev := srKind.SessionRevisionByKind(models.HTTP)
		epoch, okEp := integrations.StagingEpochOf(base)
		setGen, okSet := integrations.RecordedSetGenOf(base)
		winSig, okWin := liveWindowSig(base)
		canCachePT := okEp && okSet && okWin
		c := &h.learnIx.skip
		c.mu.Lock()
		sessHit := c.hasSess && c.sessStore == base && c.sessRev == sessRev && c.sessKindRev == sessKindRev
		sL, sN := c.sessHasLearned, c.sessHasNoise
		ptHit := canCachePT && sessHit && c.hasPT && c.sessEpoch == epoch && c.sessSetGen == setGen && c.ptWinSig == winSig && windowSigOpen(c.ptWinSig)
		ptL, ptN := c.ptHasLearned, c.ptHasNoise
		c.mu.Unlock()
		if !sessHit {
			//nolint:staticcheck // SA1019: scanNonExactGen scans the full session tier to skip learnedMatchOf when no recording carries ReqBodyNoise.
			sess, errS := db.GetSessionMocks()
			if errS != nil {
				return true
			}
			if again, ok := integrations.OutsidePoolRevision(base, models.HTTP); !ok || again != sessRev || srKind.SessionRevisionByKind(models.HTTP) != sessKindRev {
				return true
			}
			sL, sN = scan(sess)
			c.mu.Lock()
			c.hasSess, c.sessStore, c.sessRev, c.sessKindRev, c.sessHasLearned, c.sessHasNoise = true, base, sessRev, sessKindRev, sL, sN
			c.hasPT, c.ptWinSig = false, nil
			c.mu.Unlock()
			if again, ok := integrations.OutsidePoolRevision(base, models.HTTP); !ok || again != sessRev || srKind.SessionRevisionByKind(models.HTTP) != sessKindRev {
				c.mu.Lock()
				if c.hasSess && c.sessStore == base && c.sessRev == sessRev && c.sessKindRev == sessKindRev {
					c.hasSess, c.sessStore, c.sessRev, c.sessKindRev, c.hasPT, c.ptWinSig = false, nil, 0, 0, false, nil
				}
				c.mu.Unlock()
			}
		}
		if sL || (hasURLRedaction() && sN) {
			return true
		}
		if ptHit {
			return ptL || (hasURLRedaction() && ptN)
		}
		pt, errPT := db.GetPerTestMocksInWindow()
		if errPT != nil {
			return true
		}
		if len(pt) == 0 {
			ptL, ptN = false, false
		} else {
			ptL, ptN = scan(pt)
		}
		if canCachePT && windowSigOpen(winSig) {
			curRev, curRevOK := integrations.OutsidePoolRevision(base, models.HTTP)
			curEp, curEpOK := integrations.StagingEpochOf(base)
			curSet, curSetOK := integrations.RecordedSetGenOf(base)
			if curRevOK && curRev == sessRev && curEpOK && curEp == epoch && curSetOK && curSet == setGen && windowSigOpen(winSig) {
				c.mu.Lock()
				if c.hasSess && c.sessStore == base && c.sessRev == sessRev && c.sessKindRev == sessKindRev {
					c.hasPT, c.ptWinSig, c.sessEpoch, c.sessSetGen, c.ptHasLearned, c.ptHasNoise = true, winSig, epoch, setGen, ptL, ptN
				}
				c.mu.Unlock()
				againRev, aRevOK := integrations.OutsidePoolRevision(base, models.HTTP)
				againEp, aEpOK := integrations.StagingEpochOf(base)
				againSet, aSetOK := integrations.RecordedSetGenOf(base)
				if !aRevOK || againRev != sessRev || !aEpOK || againEp != epoch || !aSetOK || againSet != setGen || !windowSigOpen(winSig) {
					c.mu.Lock()
					if c.sessStore == base && c.sessRev == sessRev {
						c.hasPT, c.ptWinSig = false, nil
					}
					c.mu.Unlock()
				}
			}
		}
		return ptL || (hasURLRedaction() && ptN)
	}
	sr, ok := db.(integrations.SharedReads)
	if !ok {
		return scanNonExactGen()
	}
	sg, ok := sr.SharedGeneration(models.HTTP)
	if !ok {
		return scanNonExactGen()
	}
	view, owned, ok := sr.OwnedRecordings()
	if !ok {
		return scanNonExactGen()
	}
	sKey := learnedSharedSkipKey{store: base, shared: sg}
	c := &h.learnIx.skip
	var (
		sharedHit        bool
		sLearned, sNoise bool
		ownedHit         bool
		oLearned, oNoise bool
	)
	if len(owned) <= 4 {
		oLearned, oNoise = scan(owned)
		c.mu.Lock()
		sharedHit = c.hasShared && c.sharedKey == sKey
		sLearned, sNoise = c.sharedHasLearned, c.sharedHasNoise
		c.mu.Unlock()
	} else {
		oKey := learnedOwnedSkipKey{store: base, view: view}
		c.mu.Lock()
		sharedHit = c.hasShared && c.sharedKey == sKey
		sLearned, sNoise = c.sharedHasLearned, c.sharedHasNoise
		ownedHit = c.hasOwned && c.ownedKey == oKey
		oLearned, oNoise = c.ownedHasLearned, c.ownedHasNoise
		c.mu.Unlock()

		if !ownedHit {
			integrations.WhenRestaged(base, c, func() { c.release(base) })
			oLearned, oNoise = scan(owned)
			c.mu.Lock()
			c.ownedKey, c.hasOwned, c.ownedHasLearned, c.ownedHasNoise = oKey, true, oLearned, oNoise
			c.mu.Unlock()
			if curView, _, curOK := sr.OwnedRecordings(); !curOK || curView != view {
				c.release(base)
			}
		}
	}
	if !sharedHit {
		integrations.WhenRestaged(base, c, func() { c.release(base) })
		sharedPT, sharedS, ok := sr.SharedMocks()
		if !ok {
			return true
		}
		if again, ok := sr.SharedGeneration(models.HTTP); !ok || again != sg {
			return true
		}
		ptL, ptN := scan(sharedPT)
		sL, sN := false, false
		if !ptL || !ptN {
			sL, sN = scan(sharedS)
		}
		sLearned, sNoise = ptL || sL, ptN || sN
		c.mu.Lock()
		c.sharedKey, c.hasShared, c.sharedHasLearned, c.sharedHasNoise = sKey, true, sLearned, sNoise
		c.mu.Unlock()
		if again, ok := sr.SharedGeneration(models.HTTP); !ok || again != sg {
			c.release(base)
		}
	}
	return (oLearned || sLearned) || (hasURLRedaction() && (oNoise || sNoise))
}

// genIndexes keeps the last index of a store's reads an HTTP parser built at
// one staging generation, and the generation its last call read without one:
// an index is built on the second call that reads the same store at the same
// generation, so a store whose generation moves on every call (one not under
// exact serving) is walked as before and never pays for an index it would
// not reuse.
type pendingGenBuild[T any] struct {
	done chan struct{}
	ix   T
	ok   bool
}

type genIndexes[T any] struct {
	mu   sync.Mutex
	last T
	// key is last's; has is false while none is kept.
	key     learnIndexKey
	has     bool
	seen    learnIndexKey
	pending map[learnIndexKey]*pendingGenBuild[T]
}

// learnIndexKey names what an index is of: a store (base), and its staging
// generation (gen) or the shared generation of an open test's reads
// (shared), with url the url noise its paths are masked with.
type learnIndexKey struct {
	store  integrations.MockMemDb
	gen    uint64
	shared integrations.SharedGen
	url    string
}

// stagedKey is the key of db's reads at its staging generation now: false
// where it keeps none, is held to a staging that moved
// (integrations.RestagedGeneration: it reads nothing), or is held to a call
// that reads in a view other than the one in force
// (integrations.ElsewhereGeneration: no other call reads what it reads).
func stagedKey(db integrations.MockMemDb) (learnIndexKey, bool) {
	gen, ok := integrations.StagingGenerationOf(db, models.HTTP)
	if !ok || !integrations.KeptGeneration(gen) {
		return learnIndexKey{}, false
	}
	return learnIndexKey{gen: gen}, true
}

// sharedKey is the key of the shared part of db's reads now: false where no
// test is open, or db is held to a staging that moved (SharedReads).
func sharedKey(db integrations.MockMemDb) (learnIndexKey, bool) {
	g, ok := integrations.SharedGenerationOf(db, models.HTTP)
	if !ok {
		return learnIndexKey{}, false
	}
	return learnIndexKey{shared: g}, true
}

// of is the index of what db reads now, for base (the store db is held from:
// a store held to a call is made for each call, and shares base's reads while
// its staging is the call's), with url the url noise its paths are masked
// with; false where the call reads the store instead: db is not under exact
// serving (a consume would move the generation), keeps no staging
// generation, is held to a staging that moved, base cannot be told apart
// from another store by identity, or this is the first call to read base at
// this generation. read is the store's read the index is built from, and
// build builds it from that read.
func (x *genIndexes[T]) of(ctx context.Context, base, db integrations.MockMemDb, url string, read func() error, build func(learnIndexKey) T) (T, bool) {
	ix, _, ok := x.keyed(ctx, base, db, url, stagedKey, false, read, build)
	return ix, ok
}

// sharedOf is of for the shared part of an open test's reads
// (integrations.SharedReads), keyed on its SharedGen: read reads SharedMocks.
// The index is built on the first call that reads it, since a SharedGen
// moves on no consume and on no test's open or close, and is kept across
// tests while it holds. The key it returns is the index's.
func (x *genIndexes[T]) sharedOf(ctx context.Context, base, db integrations.MockMemDb, url string, read func() error, build func(learnIndexKey) T) (T, learnIndexKey, bool) {
	return x.keyed(ctx, base, db, url, sharedKey, true, read, build)
}

func (x *genIndexes[T]) hasCached(base, db integrations.MockMemDb, url string, sample func(integrations.MockMemDb) (learnIndexKey, bool)) bool {
	if !integrations.ExactServing(db) || base == nil || reflect.ValueOf(base).Kind() != reflect.Pointer {
		return false
	}
	key, ok := sample(db)
	if !ok {
		return false
	}
	key.store, key.url = base, url
	x.mu.Lock()
	hit := x.has && x.key == key
	x.mu.Unlock()
	return hit
}

// keyed is of with the generation sample takes of db: the index kept for
// base at that key, or one built from read, then, when sample takes the same
// key again after the read (what it read is of that one generation); on the
// second call at the key, or on the first with eager. Concurrent callers for
// the same key coalesce behind a single builder, waiting on its completion or
// on their own context; if the builder cancels or fails, the next waiter builds.
func (x *genIndexes[T]) keyed(ctx context.Context, base, db integrations.MockMemDb, url string, sample func(integrations.MockMemDb) (learnIndexKey, bool), eager bool, read func() error, build func(learnIndexKey) T) (T, learnIndexKey, bool) {
	var none T
	if !integrations.ExactServing(db) || base == nil || reflect.ValueOf(base).Kind() != reflect.Pointer {
		return none, learnIndexKey{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if ctx.Err() != nil {
			return none, learnIndexKey{}, false
		}
		key, ok := sample(db)
		if !ok {
			return none, learnIndexKey{}, false
		}
		key.store, key.url = base, url

		x.mu.Lock()
		if x.has && x.key == key {
			ix := x.last
			x.mu.Unlock()
			return ix, key, true
		}
		if p := x.pending[key]; p != nil {
			x.mu.Unlock()
			select {
			case <-p.done:
			case <-ctx.Done():
				return none, learnIndexKey{}, false
			}
			if p.ok {
				if again, ok := sample(db); ok && again.gen == key.gen && again.shared == key.shared {
					return p.ix, key, true
				}
			}
			continue
		}
		second := x.seen == key
		x.seen = key
		// The kept index is of another store, generation or url noise: let go
		// of it, and of the recordings it holds, now rather than at the next
		// build.
		x.last, x.key, x.has = none, learnIndexKey{}, false
		if !second && !eager {
			x.mu.Unlock()
			integrations.WhenRestaged(base, x, func() { x.release(base) })
			return none, learnIndexKey{}, false
		}
		p := &pendingGenBuild[T]{done: make(chan struct{})}
		if x.pending == nil {
			x.pending = make(map[learnIndexKey]*pendingGenBuild[T], 1)
		}
		x.pending[key] = p
		x.mu.Unlock()

		// And when base lets its recordings go (a staging, a store into a tree,
		// a delete, its Close), let go of what is kept of base then, rather than
		// at the next call, which may come only in a later set, or never.
		integrations.WhenRestaged(base, x, func() { x.release(base) })

		var (
			ix    T
			built bool
		)
		func() {
			defer func() {
				stillCurrent := false
				if built {
					if again, ok := sample(db); ok && again.gen == key.gen && again.shared == key.shared {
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
			if read() != nil {
				return
			}
			if ctx.Err() != nil {
				return
			}
			if again, ok := sample(db); !ok || again.gen != key.gen || again.shared != key.shared {
				// The generation moved under the read: what it read is of no one
				// generation.
				return
			}
			ix = build(key)
			built = true
		}()
		if !built {
			return none, learnIndexKey{}, false
		}
		if again, ok := sample(db); !ok || again.gen != key.gen || again.shared != key.shared {
			// base let its recordings go between the read and the keep: its
			// release ran before this index was kept (the store moves its
			// generation before it runs them). Only evict our own key so a
			// newer generation's cached index is never clobbered.
			x.releaseKey(key)
		}
		return ix, key, true
	}
}

// releaseKey drops x.last only if it still holds key, never evicting a newer
// generation's index cached concurrently.
func (x *genIndexes[T]) releaseKey(key learnIndexKey) {
	var none T
	x.mu.Lock()
	if x.has && x.key == key {
		x.last, x.key, x.has = none, learnIndexKey{}, false
	}
	x.mu.Unlock()
}

// release lets go of what x keeps of store: its index, and the key of its
// last call, which names the store.
func (x *genIndexes[T]) release(store integrations.MockMemDb) {
	var none T
	x.mu.Lock()
	if x.has && x.key.store == store {
		x.last, x.key, x.has = none, learnIndexKey{}, false
	}
	if x.seen.store == store {
		x.seen = learnIndexKey{}
	}
	x.mu.Unlock()
}

// learnIndexBuilds counts the indexes built: what the rows count to see that
// one generation builds one.
var learnIndexBuilds atomic.Int64

// learnVisits counts the recordings a learned call's scope placed (read its
// parts and destination for): what the rows count to see that a call reads
// only its bucket of the staged set.
var learnVisits atomic.Int64

// urlNoiseKey names keploy.yml's url noise, which the masked paths an index
// files recordings under are read with.
func urlNoiseKey(url []*regexp.Regexp) string {
	var b strings.Builder
	for _, re := range url {
		b.WriteString(strconv.Quote(re.String()))
	}
	return b.String()
}

// learnLook is the learn step's indexed read for one call: an index, and for
// an index of the shared part of an open test's reads, the test's unanswered
// recordings the call may be, read for it through the index of the test's
// own (learnOwned), in recorded order (owned), which lead each tier's read
// (integrations.SharedReads). gen is the staging generation the read is of.
type learnLook struct {
	ix     *learnIndex
	shared bool
	owned  []learnEntry
	gen    uint64
}

// of is the learn step's indexed read of what db reads now, for base, for a
// call of method whose masked path is masked and whose body print is computed
// lazily by livePrintFn (learnLivePrint) and liveMaskedFn
// (learnMaskedLivePrint), or false where the call reads the store instead; err
// is ctx's, where it ends while the test's own recordings are filed by their
// bodies.
func (x *learnIndexes) of(ctx context.Context, base, db integrations.MockMemDb, n learnNoise, method, masked string, body uint64, printed bool, read func() (perTest, session []*models.Mock, err error)) (learnLook, bool, error) {
	return x.ofLazy(ctx, base, db, n, method, masked, func() (uint64, bool) { return body, printed }, nil, read)
}

func (x *learnIndexes) ofLazy(ctx context.Context, base, db integrations.MockMemDb, n learnNoise, method, masked string, livePrintFn func() (uint64, bool), liveMaskedFn func(*bodyNoiseMask) (uint64, bool), read func() (perTest, session []*models.Mock, err error)) (learnLook, bool, error) {
	url := urlNoiseKey(n.url)
	if sr, ok := db.(integrations.SharedReads); ok {
		var perTest, session []*models.Mock
		ix, key, ok := x.shared.sharedOf(ctx, base, db, url, func() error {
			var ok bool
			if perTest, session, ok = sr.SharedMocks(); !ok {
				return errNoSharedReads
			}
			return nil
		}, func(key learnIndexKey) *learnIndex {
			return buildLearnIndex(key, perTest, session, n)
		})
		if ok {
			own, view, owned, ok := x.owned.of(ctx, base, sr, url, func(owned []*models.Mock) *learnOwned { return buildLearnOwned(owned, n) })
			if !ok {
				if err := ctx.Err(); err != nil {
					return learnLook{}, false, err
				}
				return learnLook{}, false, nil
			}
			ranks, err := own.ranksBody(ctx, method, masked, owned, livePrintFn, liveMaskedFn)
			if err != nil {
				return learnLook{}, false, err
			}
			at := make([]int, len(ranks))
			for i, r := range ranks {
				at[i] = own.pos[r]
			}
			gen, live, ok := ownedLive(sr, key, view, at)
			if !ok {
				return learnLook{}, false, nil
			}
			look := learnLook{ix: ix, shared: true, gen: gen}
			// live is at less the answered ones, in at's order.
			for i, k := 0, 0; i < len(ranks) && k < len(live); i++ {
				if at[i] == live[k] {
					look.owned = append(look.owned, learnEntry{m: owned[at[i]], masked: own.masked[ranks[i]]})
					k++
				}
			}
			return look, true, nil
		}
		if err := ctx.Err(); err != nil {
			return learnLook{}, false, err
		}
	}
	var perTest, session []*models.Mock
	ix, ok := x.genIndexes.of(ctx, base, db, url, func() error {
		var err error
		perTest, session, err = read()
		return err
	}, func(key learnIndexKey) *learnIndex {
		return buildLearnIndex(key, perTest, session, n)
	})
	if !ok {
		if err := ctx.Err(); err != nil {
			return learnLook{}, false, err
		}
		return learnLook{}, false, nil
	}
	return learnLook{ix: ix, gen: ix.gen}, true, nil
}

// errNoSharedReads: the store offered no shared part of its reads after its
// SharedGen said it would (a test closed between the two).
var errNoSharedReads = errors.New("the store offers no shared reads now")

// buildLearnIndex files the recordings learnedMatch's scope would place from
// the reads perTest and session (scopeReads.scope), in its order.
func buildLearnIndex(key learnIndexKey, perTest, session []*models.Mock, n learnNoise) *learnIndex {
	learnIndexBuilds.Add(1)
	ix := &learnIndex{store: key.store, gen: key.gen, url: key.url, urlPats: n.url, byPath: map[string][]int{}, wild: map[string][]int{}, bodies: newBodyFilings(&learnBodyFilings)}
	add := func(mocks []*models.Mock, perTest bool) {
		for _, m := range inRecordedOrder(filterHTTPPrimary(mocks)) {
			if m == nil || m.Spec.HTTPReq == nil {
				continue
			}
			if hasVariables(m) {
				if perTest {
					ix.varPerTest = append(ix.varPerTest, m)
				} else {
					ix.varSession = append(ix.varSession, m)
				}
				continue
			}
			rp := recordedParts(m)
			masked := n.maskedPath(rp.path)
			p := len(ix.entries)
			ix.entries = append(ix.entries, learnEntry{m: m, perTest: perTest, masked: masked})
			pk := rp.method + " " + masked
			ps := append(ix.byPath[pk], p)
			ix.byPath[pk] = ps
			if len(ps) == 2 {
				if ix.allCur == nil {
					ix.allCur = map[string]*atomic.Int64{}
				}
				ix.allCur[pk] = &atomic.Int64{}
			}
			if learnsWide(m) {
				w := rp.method + " " + strconv.Itoa(segmentCount(masked))
				ws := append(ix.wild[w], p)
				ix.wild[w] = ws
				if len(ws) == 2 {
					if ix.wildCur == nil {
						ix.wildCur = map[string]*atomic.Int64{}
					}
					ix.wildCur[w] = &atomic.Int64{}
				}
			}
		}
	}
	add(perTest, true)
	ix.split = len(ix.entries)
	add(session, false)
	return ix
}

// learnsWide reports whether a segment of m's path may be excused
// (learnSieve.shapes): an index files it under its segment count too.
func learnsWide(m *models.Mock) bool {
	return learnsURL(m) || httpMockHasRequestNoise(m)
}

// filePath lazily files byPath[key] by learnPlainPrint and learnMaskedPrint,
// sharing the filed bodyBucket between replay's positions and record's
// full-round fast path.
func (ix *learnIndex) filePath(ctx context.Context, key string, exact []int) (*bodyBucket, error) {
	ln := learnNoise{url: ix.urlPats}
	return ix.bodies.fileMasked(ctx, key, exact,
		func(p int) (uint64, bool) {
			m := ix.entries[p].m
			return learnPlainPrint(m, recordedParts(m), ln)
		},
		func(p int, cache map[string]*bodyNoiseMask) (*bodyNoiseMask, uint64, bool) {
			m := ix.entries[p].m
			return learnMaskedPrint(m, recordedParts(m), ln, cache)
		},
	)
}

// positions are the entries a call of method whose masked path is masked may
// be, in the scope's order: those filed under its path and those whose path
// may be excused at a segment, of its segment count. Of those filed under its
// path, where the bucket has more than one recording and livePrintFn returns a
// print (learnLivePrint), only the recordings of that print, matching masked
// groups (liveMaskedFn), and those whose request the learn step does not
// compare plainly: exactGroup never takes another.
func (ix *learnIndex) positions(ctx context.Context, method, masked string, livePrintFn func() (uint64, bool), liveMaskedFn func(*bodyNoiseMask) (uint64, bool)) ([]int, error) {
	key := method + " " + masked
	exact := ix.byPath[key]
	if len(exact) > 1 {
		if body, printed := livePrintFn(); printed {
			b, err := ix.filePath(ctx, key, exact)
			if err != nil {
				return nil, err
			}
			exact = b.ofMasked(body, liveMaskedFn)
		}
	}
	return joinWild(exact, ix.wild[method+" "+strconv.Itoa(segmentCount(masked))]), nil
}

// joinWild is exact and wild, of one index, in its order, each once: an
// entry a segment of whose path may be excused is filed under its path too.
func joinWild(exact, wild []int) []int {
	if len(wild) == 0 {
		return exact
	}
	out := append(append(make([]int, 0, len(exact)+len(wild)), exact...), wild...)
	slices.Sort(out)
	return slices.Compact(out)
}

// entries are the entries a call of method whose masked path is masked may
// be, in the scope's order (each tier's in recorded order: inRecordedOrder),
// less those spent reports the store dropped since the generation began. Of
// an index of an open test's shared part they are each tier's read: the
// test's unanswered recordings the call may be, then the tier's shared part,
// merged in recorded order, the test's first where two are of one instant
// and name. The shared part holds none of the test's own recordings
// (integrations.SharedReads).
func (l learnLook) entries(ctx context.Context, method, masked string, livePrintFn func() (uint64, bool), liveMaskedFn func(*bodyNoiseMask) (uint64, bool), spent func(string) bool) ([]learnEntry, error) {
	ps, err := l.ix.positions(ctx, method, masked, livePrintFn, liveMaskedFn)
	if err != nil {
		return nil, err
	}
	if !l.shared {
		out := make([]learnEntry, 0, len(ps))
		for _, p := range ps {
			if e := l.ix.entries[p]; !spent(e.m.Name) {
				out = append(out, e)
			}
		}
		return out, nil
	}
	// l.owned is the test's own the call may be already (learnOwned.ranksBody).
	owned := l.owned
	out := make([]learnEntry, 0, 2*len(owned)+len(ps))
	i := 0
	for _, perTest := range []bool{true, false} {
		var tier []learnEntry
		for ; i < len(ps) && (ps[i] < l.ix.split) == perTest; i++ {
			e := l.ix.entries[ps[i]]
			if spent(e.m.Name) {
				continue
			}
			tier = append(tier, e)
		}
		out = mergeRecorded(out, owned, tier, perTest)
	}
	return out, nil
}

// mergeRecorded appends to out the entries owned (each of the tier perTest
// says) and shared, each in recorded order, merged in recorded order: what
// inRecordedOrder gives of owned then shared.
func mergeRecorded(out, owned, shared []learnEntry, perTest bool) []learnEntry {
	i, j := 0, 0
	for i < len(owned) || j < len(shared) {
		if i < len(owned) && (j == len(shared) || !recordedFirst(shared[j].m, owned[i].m)) {
			e := owned[i]
			e.perTest = perTest
			out = append(out, e)
			i++
			continue
		}
		out = append(out, shared[j])
		j++
	}
	return out
}

// scopeOfEntries is r's scope for the live request, as scopeReads.scope
// builds it from a read with sieve set (learnedGroup), from entries, the
// entries the call may be of an index (learnLook.entries) or of the store's
// key indexes (keyedLearnEntries). The candidates it leaves out are those
// the sieve shapes none of, which exactGroup never takes; the own recordings
// that answered and that the store let go are spent, never shaped, and left
// out too.
func scopeOfEntries(r scopeReads, entries []learnEntry, live httpParts, liveShape learn.Shape, n learnNoise) scope {
	var sc scope
	var poolCands []learn.Candidate
	var poolMocks []*models.Mock
	for _, e := range entries {
		learnVisits.Add(1)
		rp := recordedParts(e.m)
		d := destOf(live, rp)
		if operationKey(rp.method, d, segmentCount(e.masked)) != liveShape.Key {
			continue
		}
		c, own := r.candidateOf(e.m, e.perTest, rp, d, e.masked, n, true)
		if own {
			sc.cands, sc.mocks, sc.own = append(sc.cands, c), append(sc.mocks, e.m), append(sc.own, true)
		} else {
			poolCands, poolMocks = append(poolCands, c), append(poolMocks, e.m)
		}
	}
	sc.cands, sc.mocks = append(sc.cands, poolCands...), append(sc.mocks, poolMocks...)
	for range poolCands {
		sc.own = append(sc.own, false)
	}
	return sc
}

// mockSpentOf is db's MockSpent, or none spent where db keeps no staging
// generation.
func mockSpentOf(db integrations.MockMemDb) func(string) bool {
	if sg, ok := db.(integrations.StagingGenerations); ok {
		return sg.MockSpent
	}
	return func(string) bool { return false }
}

// unspentOnce hands each list a verify compares back less the recordings
// gone reports (what the store reports spent), reading gone once for each
// recording, by its name, for every list. Another call's consume can land
// between two reads of one recording's account (two identical calls at
// once, the call recorded twice): read twice, the recording would be dropped
// from one list and kept in the other, a difference the index never made.
// Read once, after the verify's read of the store, it is dropped from both
// or from neither: what the store reports spent only grows while a staging
// generation holds, so a recording the index found and the read lacks was
// spent before the read, and one the read holds was not spent when the index
// was read. A verify compares the lists only while its generation held to
// the last of these reads: one read under a later generation is of another
// view (a test's end), whose spent are not the read's.
func unspentOnce(gone func(*models.Mock) bool) func([]*models.Mock) []*models.Mock {
	read := map[string]bool{}
	return func(ms []*models.Mock) []*models.Mock {
		return slices.DeleteFunc(slices.Clone(ms), func(m *models.Mock) bool {
			was, ok := read[m.Name]
			if !ok {
				was = gone(m)
				read[m.Name] = was
			}
			return was
		})
	}
}

// learnedGroupOf is learnedGroup for the live request: through h's indexed
// read of db (learnIndexes.of) where there is one (never with reread), else
// through db's key indexes (keyedLearnEntries) where it reads by key, else
// from db's reads. In the exact view's verify mode a group found
// through an index is compared with the one every candidate of a read
// gives, as is its owner of each recording of it, and a difference panics.
func (h *HTTP) learnedGroupOf(ctx context.Context, base, db integrations.MockMemDb, tracker *learn.Tracker, live httpParts, liveShape learn.Shape, n learnNoise, reread bool) ([]*models.Mock, func(*models.Mock) bool, error) {
	return h.learnedGroupOfLazy(ctx, base, db, tracker, live, func() learn.Shape { return liveShape }, n, reread)
}

func (h *HTTP) learnedGroupOfLazy(ctx context.Context, base, db integrations.MockMemDb, tracker *learn.Tracker, live httpParts, liveShapeFn func() learn.Shape, n learnNoise, reread bool) ([]*models.Mock, func(*models.Mock) bool, error) {
	return h.learnedGroupCore(ctx, base, db, tracker, live, liveShapeFn, n, reread, false)
}

// learnedGroupForReplay is learnedGroupOfLazy for replay's learnedMatchOf:
// avoids building full JSON DOM shapes (learn.DecodeJSON / learn.JSONLeaves /
// reorderedArrays / prune) when recorded and live bodies are byte-identical
// (comparing head-only shapes) or when a single-entry plain/masked streaming
// print already proves the bodies cannot match.
func (h *HTTP) learnedGroupForReplay(ctx context.Context, base, db integrations.MockMemDb, tracker *learn.Tracker, live httpParts, liveShapeFn func() learn.Shape, n learnNoise, reread bool) ([]*models.Mock, func(*models.Mock) bool, error) {
	return h.learnedGroupCore(ctx, base, db, tracker, live, liveShapeFn, n, reread, true)
}

func (h *HTTP) learnedGroupCore(ctx context.Context, base, db integrations.MockMemDb, tracker *learn.Tracker, live httpParts, liveShapeFn func() learn.Shape, n learnNoise, reread, rawFast bool) ([]*models.Mock, func(*models.Mock) bool, error) {
	read := func() (scopeReads, error) { return h.learnReads(db, tracker) }
	var look learnLook
	indexed := false
	sieve := n.learnSieveOf(live)
	declaresSources := integrations.DeclaresSources(db)
	var (
		printComputed bool
		printSum      uint64
		printOK       bool
	)
	livePrintFn := func() (uint64, bool) {
		if !printComputed {
			printSum, printOK = n.learnLivePrint(live)
			printComputed = true
		}
		return printSum, printOK
	}
	var liveMaskedFn func(*bodyNoiseMask) (uint64, bool)
	if !declaresSources {
		liveMaskedFn = func(mask *bodyNoiseMask) (uint64, bool) {
			return n.learnMaskedLivePrint(live, mask)
		}
	}
	if !reread {
		var err error
		look, indexed, err = h.learnIx.ofLazy(ctx, base, db, n, live.method, sieve.masked, livePrintFn, liveMaskedFn, func() ([]*models.Mock, []*models.Mock, error) {
			r, err := read()
			return r.perTest, r.session, err
		})
		if err != nil {
			return nil, nil, err
		}
	}
	var entries []learnEntry
	gen := look.gen
	if indexed {
		var err error
		if entries, err = look.entries(ctx, live.method, sieve.masked, livePrintFn, liveMaskedFn, mockSpentOf(db)); err != nil {
			return nil, nil, err
		}
	} else {
		// With no index of its own (no exact view, or a reread) the call
		// reads the recordings it may be through the store's key indexes,
		// which read the store as it is now, as its read does.
		gen, _ = integrations.StagingGenerationOf(db, models.HTTP)
		body, printed := livePrintFn()
		entries, indexed = keyedLearnEntries(db, n, live.method, sieve.masked, body, printed)
	}
	if !indexed {
		r, err := read()
		if err != nil {
			return nil, nil, err
		}
		if len(r.perTest) == 0 && len(r.session) == 0 {
			return nil, nil, nil
		}
		if rawFast && !r.verify {
			entries = entriesFromScopeReads(r, n)
			r.sieve = sieve
			group, owner, err := exactGroupFromEntriesFast(ctx, r, entries, live, liveShapeFn, n, livePrintFn, liveMaskedFn, declaresSources)
			return group, owner, err
		}
		group, owner := r.learnedGroup(live, liveShapeFn(), n, n.learnSieveOf(live))
		return group, owner, nil
	}
	verify := h.verifying()
	if !verify && len(entries) == 0 {
		return nil, nil, nil
	}
	r := h.learnRules(db, tracker)
	if verify {
		r = r.answersOnce()
	}
	r.sieve = sieve
	var (
		group []*models.Mock
		owner func(*models.Mock) bool
	)
	if rawFast {
		var err error
		group, owner, err = exactGroupFromEntriesFast(ctx, r, entries, live, liveShapeFn, n, livePrintFn, liveMaskedFn, declaresSources)
		if err != nil {
			return nil, nil, err
		}
	} else {
		liveShape := liveShapeFn()
		sc := scopeOfEntries(r, entries, live, liveShape, n)
		group, owner = exactGroup(liveShape, sc, false), sc.owner()
	}
	if verify {
		liveShape := liveShapeFn()
		full, err := read()
		if err != nil {
			return nil, nil, err
		}
		// Another call's consume between the index's look and the read
		// drops a recording from the read alone, and a test's open or close
		// moves the generation: both are compared less what the store
		// reports spent after the read (unspentOnce), and only while the
		// staging generation the indexed read is of held to the last of
		// those reports.
		full.answered, full.answeredMocks = r.answered, r.answeredMocks
		fsc := full.scope(live, liveShape, n, true)
		all, allOwner := exactGroup(liveShape, fsc, false), fsc.owner()
		spentNow := mockSpentOf(db)
		unspent := unspentOnce(func(m *models.Mock) bool { return spentNow(m.Name) })
		got, want := unspent(group), unspent(all)
		if again, _ := integrations.StagingGenerationOf(db, models.HTTP); again == gen {
			if !slices.Equal(want, got) {
				panic(fmt.Sprintf("exact view verify: indexed learned group of %s %s: indexed %v, read %v", live.method, live.path, strictNames(got), strictNames(want)))
			}
			for _, m := range got {
				if owner(m) != allOwner(m) {
					panic(fmt.Sprintf("exact view verify: indexed learned group of %s %s: %s is the open test's own %v through the index, %v from a read", live.method, live.path, m.Name, owner(m), allOwner(m)))
				}
			}
		}
	}
	return group, owner, nil
}

// entriesFromScopeReads flattens r.perTest and r.session into learnEntry
// order matching buildLearnIndex / scopeReads.scope.
func entriesFromScopeReads(r scopeReads, n learnNoise) []learnEntry {
	var out []learnEntry
	add := func(mocks []*models.Mock, perTest bool) {
		for _, m := range inRecordedOrder(filterHTTPPrimary(mocks)) {
			if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
				continue
			}
			rp := recordedParts(m)
			out = append(out, learnEntry{m: m, perTest: perTest, masked: n.maskedPath(rp.path)})
		}
	}
	add(r.perTest, true)
	add(r.session, false)
	return out
}

// exactGroupFromEntriesFast computes exactGroup(liveShape, scopeOfEntries(...), false)
// without materializing JSON DOM shapes when recorded and live bodies are
// byte-identical (comparing head-only shapes via shapeHead) or when a
// streaming print mismatch already proves a non-identical plain/masked body
// cannot match.
func exactGroupFromEntriesFast(
	ctx context.Context,
	r scopeReads,
	entries []learnEntry,
	live httpParts,
	liveShapeFn func() learn.Shape,
	n learnNoise,
	livePrintFn func() (uint64, bool),
	liveMaskedFn func(*bodyNoiseMask) (uint64, bool),
	declaresSources bool,
) ([]*models.Mock, func(*models.Mock) bool, error) {
	liveOpKey := operationKey(live.method, sameDest, segmentCount(r.sieve.masked))
	var (
		liveHead      learn.Shape
		liveHeadReady bool
		ownGroup      []*models.Mock
		poolGroup     []*models.Mock
		ownSet        map[*models.Mock]bool
	)
	getLiveHead := func() learn.Shape {
		if !liveHeadReady {
			liveHead = n.shapeHead(live, sameDest)
			liveHeadReady = true
		}
		return liveHead
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		learnVisits.Add(1)
		rp := recordedParts(e.m)
		d := destOf(live, rp)
		if operationKey(rp.method, d, segmentCount(e.masked)) != liveOpKey {
			continue
		}
		own, _ := ownership(e.m, e.perTest, r.owner, r.windows, r.inFlight, r.pools)
		own = own && r.open && !e.m.IsProtocolPhase()
		spent := own && r.answered(e.m.Name)
		if !r.sieve.shapes(e.m, e.masked, spent) {
			continue
		}
		if own {
			if ownSet == nil {
				ownSet = map[*models.Mock]bool{}
			}
			ownSet[e.m] = true
		}
		if spent {
			continue
		}
		// Fast path 1: full raw-byte body equality under the same media type
		// guarantees identical body fixed parts, identical body leaves, and
		// identical JSON body trees in learn.Compare — compare head only.
		if n.hold == nil && sameRawBody(rp, live) {
			lh := getLiveHead()
			rh := n.shapeHead(rp, d)
			if diff := learn.Compare(lh, rh, n.known(e.m)); diff.Structural == "" && len(diff.Drift) == 0 && len(diff.Reordered) == 0 {
				if own {
					ownGroup = append(ownGroup, e.m)
				} else {
					poolGroup = append(poolGroup, e.m)
				}
			}
			continue
		}
		// Fast path 2: when bodies are not byte-equal and the recording has no
		// obfuscation noise, reject via streaming body print before building
		// JSON DOM shapes (handles single-entry buckets and unindexed reads).
		if !httpMockHasRequestNoise(e.m) {
			if liveSum, printed := livePrintFn(); printed {
				if recSum, ok := learnPlainPrint(e.m, rp, n); ok {
					if recSum != liveSum {
						continue
					}
				} else if !declaresSources {
					if mask, recSum, ok := learnMaskedPrint(e.m, rp, n, nil); ok {
						if mask == nil {
							if recSum != liveSum {
								continue
							}
						} else if liveMaskedFn != nil {
							if mSum, mOK := liveMaskedFn(mask); mOK && mSum != recSum {
								continue
							}
						}
					}
				}
			}
		}
		// Fast path 3: on large JSON bodies (>= 32 KiB) with simple dotted
		// ReqBodyNoise (e.g. body.ts), no user body noise, no clocks, no
		// obfuscation noise, no declared sources, and same media type, stream
		// the JSON body comparison without building multi-GB DOM shapes.
		const largeLearnStreamBytes = 32 << 10
		if n.hold == nil && n.body.Empty() && !httpMockHasRequestNoise(e.m) && len(e.m.Spec.Clocks) == 0 &&
			!declaresSources && rp.mediaType == live.mediaType &&
			rp.mediaType != "application/x-www-form-urlencoded" &&
			!strings.HasPrefix(rp.mediaType, "multipart/") &&
			rp.header["content-encoding"] == "" && live.header["content-encoding"] == "" &&
			!hasGzipMagic(rp.body) && !hasGzipMagic(live.body) &&
			(len(rp.body) >= largeLearnStreamBytes || len(live.body) >= largeLearnStreamBytes) {
			if mask, ok := parseBodyNoiseMask(e.m.Spec.ReqBodyNoise, true, nil); ok {
				if diffs, streamed := streamJSONDiffsMaskedLearn(rp.body, live.body, mask, 1); streamed {
					if len(diffs) == 0 {
						lh := getLiveHead()
						rh := n.shapeHead(rp, d)
						if diff := learn.Compare(lh, rh, n.known(e.m)); diff.Structural == "" && len(diff.Drift) == 0 && len(diff.Reordered) == 0 {
							if own {
								ownGroup = append(ownGroup, e.m)
							} else {
								poolGroup = append(poolGroup, e.m)
							}
						}
					}
					continue
				}
			}
		}
		ls := liveShapeFn()
		rs := n.shape(rp, d)
		if diff := learn.Compare(ls, rs, n.known(e.m)); diff.Structural == "" && len(diff.Drift) == 0 && len(diff.Reordered) == 0 {
			if own {
				ownGroup = append(ownGroup, e.m)
			} else {
				poolGroup = append(poolGroup, e.m)
			}
		}
	}
	group := append(ownGroup, poolGroup...)
	owner := func(m *models.Mock) bool { return ownSet[m] }
	return group, owner, nil
}
