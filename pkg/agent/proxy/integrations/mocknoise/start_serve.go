package mocknoise

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	// startServeMaxWHOValueBytes caps any single WHO value checked by StartServe.
	// Any place longer than this is treated as unreadable (not agreed).
	startServeMaxWHOValueBytes = 4096

	// startServeMaxNarrowPostings caps how many postings a key may hold to be
	// considered narrow enough for candidate loading. Keys wider than this are
	// skipped during candidate loading without decoding their recordings.
	startServeMaxNarrowPostings = 64

	// startServeMaxCachedEntries bounds per-index memo maps so StartServeIndex
	// never grows without bound on adversarial high-cardinality shapes.
	startServeMaxCachedEntries = 4096
)

// StartWHOPlace identifies one canonical WHO place and its exact value for
// app-start matching (produced by the frozen JSON WHO extractor or a protocol's
// own connection/header identity slots).
type StartWHOPlace struct {
	Path  string
	Value string
}

// StartWHOSet holds the complete set of WHO places extracted for one live call
// or one recorded mock. Complete MUST be false whenever any WHO place could
// not be read reliably (truncated, corrupt, >4096 bytes, NUL/non-UTF-8, or
// duplicate JSON object keys); an incomplete set is never treated as agreed.
type StartWHOSet struct {
	Places   []StartWHOPlace
	Complete bool
}

// StartServeSpec configures one app-start lookup through StartServe.
//
// The parser supplies only:
//   - ShapeKey: coalescing key for "once per shape" fallback/probe caching.
//   - ExactKey: optional key for the byte-for-byte equal recording; when set,
//     StartServe checks ExactKey FIRST (regardless of position among thousands
//     of earlier unclear recordings) before falling back to Keys.
//   - ExactEqual: optional byte-for-byte equality predicate for ExactKey
//     candidates (defaults to Same when nil).
//   - Keys: all live scalar key values (raw UUIDs/ULIDs/IDs INCLUDED).
//   - LiveWHO: live WHO places (Complete=false fails closed to Fallback).
//   - RangeByKey: keyed app-start ranger (wired to integrations.RangeAppStartByKeys).
//   - LoadByName: optional direct loader by recording name (leave nil when using
//     integrations.RangeAppStartByKeysFunc so RangeByKey's wrapped load guards apply).
//   - Same: parser's own complete comparison over one candidate recording.
//   - RecWHO: recorded WHO places for one candidate recording.
//   - Claim: atomic claim door (e.g. ClaimAppStartDiskMock).
//   - GuardKeys: optional sentinel/guard keys (e.g. redacted, masked, or
//     overflow recording buckets) that must all be empty on the keyed index
//     before StartServe may prove nothing in the staged set can fit this call
//     (0-decode FastNoMatch). Guard key emptiness is memoized once per staged
//     set on idx and cleared on Reset/Close.
//   - FastNoMatchWhenEmpty: opt-in to 0-decode FastNoMatch when ExactKey and
//     all Keys are indexed with 0 postings even if GuardKeys is empty.
type StartServeSpec struct {
	ShapeKey             string
	ExactKey             string
	ExactEqual           func(rec *models.Mock) bool
	Keys                 []string
	GuardKeys            []string
	FastNoMatchWhenEmpty bool
	LiveWHO              StartWHOSet
	RangeByKey           func(key string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error)
	LoadByName           func(name string) (*models.Mock, error)
	Same                 func(rec *models.Mock) bool
	RecWHO               func(rec *models.Mock) StartWHOSet
	Claim                func(rec *models.Mock) (served *models.Mock, ok bool, err error)
}

// StartServeResult reports the outcome of one StartServe call.
type StartServeResult struct {
	// Mock is non-nil iff Hit is true: exactly one candidate passed Same and
	// exact agreement on every WHO place, and Claim succeeded.
	Mock *models.Mock
	// Hit is true when StartServe answered the call uniquely and safely.
	Hit bool
	// Fallback is true when StartServe did not answer (0 or >=2 candidates left,
	// unreadable WHO, guard bucket non-empty, or unindexed store) so the caller
	// should run the way before.
	Fallback bool
	// FastNoMatch is true when StartServe proved from the keyed index alone
	// (0 decodes) that neither ExactKey, nor any key in Keys, nor any key in
	// GuardKeys has any postings in the staged set (with LiveWHO.Complete and
	// >=1 place and no wide/unindexed key). Hit and Fallback are both false, so
	// the caller can refuse immediately without running the slow fallback path.
	FastNoMatch bool
}

type startServeFlight struct {
	done        chan struct{}
	err         error
	completed   bool
	ambiguous   bool
	fastNoMatch bool
	aborted     bool
	closed      bool
}

func (fl *startServeFlight) closeLocked() {
	if !fl.closed {
		fl.closed = true
		close(fl.done)
	}
}

// StartServeIndex caches per-(store, kind) singleflight state across concurrent
// app-start callers so ambiguous key probes and per-shape fallback builds run
// at most once per shape (not once per caller). Safe for concurrent use; call
// Reset on restage and Close when the store closes.
type StartServeIndex struct {
	closed atomic.Bool

	mu               sync.Mutex
	epoch            uint64
	ambiguousKeys    map[string]struct{}
	fastNoMatchKeys  map[string]struct{}
	guardHasPostings map[string]bool
	ambiguousFlights map[string]*startServeFlight
	shapeDone        map[string]struct{}
	shapeFlights     map[string]*startServeFlight
}

// NewStartServeIndex allocates a fresh per-(store, kind) StartServeIndex.
func NewStartServeIndex() *StartServeIndex {
	return &StartServeIndex{}
}

// Reset drops all cached per-shape and per-key state (for example on restage),
// bumps the generation epoch so stale in-flight calls cannot poison the next
// generation, and wakes all currently waiting callers so none can hang.
func (idx *StartServeIndex) Reset() {
	if idx == nil {
		return
	}
	idx.mu.Lock()
	idx.epoch++
	for _, fl := range idx.ambiguousFlights {
		fl.aborted = true
		fl.closeLocked()
	}
	for _, fl := range idx.shapeFlights {
		fl.aborted = true
		fl.closeLocked()
	}
	idx.ambiguousKeys = nil
	idx.fastNoMatchKeys = nil
	idx.guardHasPostings = nil
	idx.ambiguousFlights = nil
	idx.shapeDone = nil
	idx.shapeFlights = nil
	idx.mu.Unlock()
}

// Close marks idx closed and releases all cached state, waking any waiters.
func (idx *StartServeIndex) Close() {
	if idx == nil {
		return
	}
	idx.closed.Store(true)
	idx.Reset()
}

// DoShapeOnce runs fn at most once per shapeKey across concurrent callers on
// idx, using a ctx-aware singleflight so a canceled waiter unblocks immediately
// without canceling or poisoning sibling callers. If fn returns an error, that
// error is shared with callers waiting on the same flight while leaving the
// shape unmarked so a later caller may retry cleanly. If fn panics or Reset
// runs mid-flight, waiting callers unblock cleanly and never hang.
func (idx *StartServeIndex) DoShapeOnce(ctx context.Context, shapeKey string, fn func(context.Context) error) error {
	if fn == nil {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if idx == nil || idx.closed.Load() || shapeKey == "" {
		return fn(ctx)
	}
	for {
		idx.mu.Lock()
		if idx.closed.Load() {
			idx.mu.Unlock()
			return fn(ctx)
		}
		if idx.shapeDone != nil {
			if _, ok := idx.shapeDone[shapeKey]; ok {
				idx.mu.Unlock()
				return nil
			}
		}
		if idx.shapeFlights != nil {
			if fl := idx.shapeFlights[shapeKey]; fl != nil {
				idx.mu.Unlock()
				if ctx != nil {
					select {
					case <-fl.done:
					case <-ctx.Done():
						return ctx.Err()
					}
				} else {
					<-fl.done
				}
				if fl.aborted {
					continue
				}
				return fl.err
			}
		}
		if idx.shapeFlights == nil {
			idx.shapeFlights = make(map[string]*startServeFlight, 8)
		}
		fl := &startServeFlight{done: make(chan struct{})}
		startEpoch := idx.epoch
		idx.shapeFlights[shapeKey] = fl
		idx.mu.Unlock()

		// Run leader with WithoutCancel so a canceled leader ctx does not poison
		// concurrent waiters, while still respecting fn's own error. Defer
		// cleanup guarantees a panic in fn never hangs waiting callers.
		leadCtx := ctx
		if leadCtx != nil {
			leadCtx = context.WithoutCancel(leadCtx)
		}
		var err error
		panicked := true
		func() {
			defer func() {
				idx.mu.Lock()
				if idx.shapeFlights != nil && idx.shapeFlights[shapeKey] == fl {
					delete(idx.shapeFlights, shapeKey)
				}
				if !panicked && err == nil && !idx.closed.Load() && idx.epoch == startEpoch {
					if idx.shapeDone == nil {
						idx.shapeDone = make(map[string]struct{}, 8)
					} else if len(idx.shapeDone) >= startServeMaxCachedEntries {
						clear(idx.shapeDone)
					}
					idx.shapeDone[shapeKey] = struct{}{}
				}
				if !fl.closed {
					if panicked {
						fl.aborted = true
					} else {
						fl.err = err
					}
					fl.closeLocked()
				}
				idx.mu.Unlock()
			}()
			err = fn(leadCtx)
			panicked = false
		}()

		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
}

// StartServe resolves one app-start call through the shared keyed index:
//  1. Probes spec.Keys (raw IDs/UUIDs included) via spec.RangeByKey with zero
//     decodes during count probing.
//  2. Loads only narrow candidates (<= 64 postings per key) across the union
//     of all narrow keys (so a colliding request counter never rules out a
//     recorded customer beside it) and accepts a recording ONLY when
//     spec.Same(rec) is true AND every WHO place in LiveWHO and RecWHO is
//     readable and agrees byte-for-byte.
//  3. Serves iff EXACTLY ONE candidate survives (and Claim succeeds); otherwise
//     returns Fallback=true so the caller falls back to the way before, with
//     ambiguous probes coalesced once per (shape, keys, liveWHO) via idx.
func StartServe(ctx context.Context, idx *StartServeIndex, spec StartServeSpec) (StartServeResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return StartServeResult{}, err
		}
	}
	if spec.RangeByKey == nil || spec.Same == nil || spec.RecWHO == nil || (len(spec.Keys) == 0 && spec.ExactKey == "") {
		return StartServeResult{Fallback: true}, nil
	}
	if !startWHOSetValid(spec.LiveWHO) {
		return StartServeResult{Fallback: true}, nil
	}

	// Deduplicate non-empty keys without allocating a map for the common <=8 case.
	var dedupBuf [8]string
	keys := dedupBuf[:0]
	var seenKeys map[string]struct{}
	for _, k := range spec.Keys {
		if k == "" {
			continue
		}
		if len(keys) < len(dedupBuf) && seenKeys == nil {
			dup := false
			for _, prev := range keys {
				if prev == k {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			keys = append(keys, k)
			continue
		}
		if seenKeys == nil {
			seenKeys = make(map[string]struct{}, len(spec.Keys))
			for _, prev := range keys {
				seenKeys[prev] = struct{}{}
			}
		}
		if _, dup := seenKeys[k]; dup {
			continue
		}
		seenKeys[k] = struct{}{}
		keys = append(keys, k)
	}
	if len(keys) == 0 && spec.ExactKey == "" {
		return StartServeResult{Fallback: true}, nil
	}

	// Coalesce repeated/concurrent calls on an already-known ambiguous or
	// fast-no-match (shape, exactKey, keys, guardKeys, liveWHO) tuple with
	// length-prefixed canonical encoding.
	var probeKey string
	if idx != nil && spec.ShapeKey != "" {
		probeKey = buildStartProbeKey(spec.ShapeKey, spec.ExactKey, keys, spec.GuardKeys, spec.FastNoMatchWhenEmpty, spec.LiveWHO)
		if ambig, fastEmpty := idx.lookupProbeMemo(probeKey); ambig {
			return StartServeResult{Fallback: true}, nil
		} else if fastEmpty {
			return StartServeResult{FastNoMatch: true}, nil
		}
	}

	// Coalesce concurrent callers probing the exact same tuple so an ambiguous
	// or fast-no-match 300-caller wave runs only 1 probe pass.
	probeCompleted := false
	probeAmbiguous := false
	probeFastNoMatch := false
	var probeErr error
	setProbeErr := func(err error) {
		if err != nil &&
			(ctx == nil || ctx.Err() == nil) &&
			!errors.Is(err, context.Canceled) &&
			!errors.Is(err, context.DeadlineExceeded) {
			probeErr = err
		}
	}
	if idx != nil && probeKey != "" {
		fl, startEpoch, waited, hitAmbig, hitFastNoMatch, err := idx.waitOrStartProbe(ctx, probeKey)
		if err != nil {
			return StartServeResult{}, err
		}
		if hitAmbig {
			return StartServeResult{Fallback: true}, nil
		}
		if hitFastNoMatch {
			return StartServeResult{FastNoMatch: true}, nil
		}
		if waited {
			// Leader finished cleanly without marking ambiguous/fast-no-match;
			// re-check once and run this caller's own lookup/claim.
			if ambig, fastEmpty := idx.lookupProbeMemo(probeKey); ambig {
				return StartServeResult{Fallback: true}, nil
			} else if fastEmpty {
				return StartServeResult{FastNoMatch: true}, nil
			}
		} else if fl != nil {
			defer func() {
				idx.finishProbe(probeKey, fl, startEpoch, probeCompleted, probeAmbiguous, probeFastNoMatch, probeErr)
			}()
		}
	}

	allKeysIndexedAndZero := len(keys) > 0 && spec.LiveWHO.Complete && len(spec.LiveWHO.Places) > 0

	// Phase 0: Check ExactKey FIRST (byte-for-byte equal recording by key,
	// regardless of its position among thousands of earlier unclear recordings).
	if spec.ExactKey != "" {
		exactPred := spec.ExactEqual
		if exactPred == nil {
			exactPred = spec.Same
		}
		var (
			exactWinner  *models.Mock
			exactMatches int
			exactUnread  bool
			exactTrunc   bool
			exactLoadErr error
			exactLoaded  int
		)
		usedIdx, rErr := spec.RangeByKey(spec.ExactKey, func(_ string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				exactLoadErr = ctx.Err()
				return false
			}
			if exactLoaded >= startServeMaxNarrowPostings {
				exactTrunc = true
				return false
			}
			exactLoaded++
			rec, err := load()
			if err != nil {
				exactLoadErr = err
				return false
			}
			if rec == nil || !exactPred(rec) {
				return true
			}
			recWHO := spec.RecWHO(rec)
			if !startWHOSetValid(recWHO) {
				exactUnread = true
				exactWinner = nil
				return false
			}
			if !startWHOAgree(spec.LiveWHO, recWHO) {
				return true
			}
			exactMatches++
			if exactMatches == 1 {
				exactWinner = rec
				return true
			}
			exactWinner = nil
			return false
		})
		if exactLoadErr != nil {
			setProbeErr(exactLoadErr)
			return StartServeResult{}, exactLoadErr
		}
		if rErr != nil {
			setProbeErr(rErr)
			return StartServeResult{}, rErr
		}
		if !usedIdx {
			probeCompleted = true
			return StartServeResult{Fallback: true}, nil
		}
		if exactLoaded > 0 {
			allKeysIndexedAndZero = false
		}
		if exactUnread || exactTrunc {
			probeCompleted = true
			return StartServeResult{Fallback: true}, nil
		}
		if exactMatches >= 2 {
			probeCompleted = true
			probeAmbiguous = true
			return StartServeResult{Fallback: true}, nil
		}
		if exactMatches == 1 && exactWinner != nil {
			probeCompleted = true
			if spec.Claim != nil {
				served, ok, err := spec.Claim(exactWinner)
				if err != nil {
					return StartServeResult{}, err
				}
				if !ok {
					return StartServeResult{Fallback: true}, nil
				}
				if served != nil {
					exactWinner = served
				}
			}
			return StartServeResult{Mock: exactWinner, Hit: true}, nil
		}
		if len(keys) == 0 {
			probeCompleted = true
			return StartServeResult{Fallback: true}, nil
		}
	}

	// Step 1: 0-decode count probe across keys to find narrow keys (1..64 postings).
	type narrowKey struct {
		key       string
		count     int
		firstName string
		names     []string
	}
	var narrowBuf [4]narrowKey
	narrow := narrowBuf[:0]
	for _, k := range keys {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return StartServeResult{}, err
			}
		}
		cnt := 0
		var firstName string
		var names []string
		usedIdx, rErr := spec.RangeByKey(k, func(name string, _ func() (*models.Mock, error)) bool {
			cnt++
			if spec.LoadByName != nil && name != "" && cnt <= startServeMaxNarrowPostings {
				if cnt == 1 {
					firstName = name
				} else {
					if names == nil {
						names = make([]string, 0, 4)
						if firstName != "" {
							names = append(names, firstName)
						}
					}
					names = append(names, name)
				}
			}
			return cnt <= startServeMaxNarrowPostings
		})
		if rErr != nil {
			setProbeErr(rErr)
			return StartServeResult{}, rErr
		}
		if !usedIdx {
			probeCompleted = true
			return StartServeResult{Fallback: true}, nil
		}
		if cnt > 0 {
			allKeysIndexedAndZero = false
		}
		if cnt >= 1 && cnt <= startServeMaxNarrowPostings {
			narrow = append(narrow, narrowKey{key: k, count: cnt, firstName: firstName, names: names})
		}
	}
	if len(narrow) == 0 {
		if allKeysIndexedAndZero && (len(spec.GuardKeys) > 0 || spec.FastNoMatchWhenEmpty) {
			guardAllEmpty := true
			checkedGuards := 0
			for _, gk := range spec.GuardKeys {
				if gk == "" {
					guardAllEmpty = false
					break
				}
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return StartServeResult{}, err
					}
				}
				hasPostings, usedIdx, gErr := checkStartGuardKey(idx, gk, spec.RangeByKey)
				if gErr != nil {
					setProbeErr(gErr)
					return StartServeResult{}, gErr
				}
				if !usedIdx || hasPostings {
					guardAllEmpty = false
					break
				}
				checkedGuards++
			}
			if guardAllEmpty && (checkedGuards > 0 || spec.FastNoMatchWhenEmpty) {
				probeCompleted = true
				probeFastNoMatch = true
				return StartServeResult{FastNoMatch: true}, nil
			}
		}
		probeCompleted = true
		return StartServeResult{Fallback: true}, nil
	}

	// Order narrow keys by ascending posting count (insertion sort, tiny N).
	for i := 1; i < len(narrow); i++ {
		cur := narrow[i]
		j := i - 1
		for j >= 0 && narrow[j].count > cur.count {
			narrow[j+1] = narrow[j]
			j--
		}
		narrow[j+1] = cur
	}

	// Step 2: Load narrow candidates and filter by Same(rec) && WHO agreement.
	// Stop immediately on the 2nd matching candidate (ambiguous -> Fallback)
	// or on any Same(rec) candidate with an unreadable WHO set (fail closed).
	var (
		winner        *models.Mock
		matchedCount  int
		unreadableWHO bool
		loadErr       error
		seenNames     map[string]struct{}
		firstName     string
	)
	checkLoaded := func(rec *models.Mock) bool {
		if rec == nil {
			return true
		}
		if !spec.Same(rec) {
			return true
		}
		recWHO := spec.RecWHO(rec)
		if !startWHOSetValid(recWHO) {
			unreadableWHO = true
			winner = nil
			return false
		}
		if !startWHOAgree(spec.LiveWHO, recWHO) {
			return true
		}
		matchedCount++
		if matchedCount == 1 {
			winner = rec
			return true
		}
		winner = nil
		return false
	}

	alreadySeen := func(name string) bool {
		if name == "" {
			return false
		}
		if firstName == "" && seenNames == nil {
			firstName = name
			return false
		}
		if seenNames == nil {
			if name == firstName {
				return true
			}
			seenNames = make(map[string]struct{}, 8)
			seenNames[firstName] = struct{}{}
			seenNames[name] = struct{}{}
			return false
		}
		if _, dup := seenNames[name]; dup {
			return true
		}
		seenNames[name] = struct{}{}
		return false
	}

	totalLoaded := 0
	for _, nk := range narrow {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return StartServeResult{}, err
			}
		}
		canLoadByName := spec.LoadByName != nil &&
			((nk.count == 1 && nk.firstName != "") || len(nk.names) == nk.count)
		if canLoadByName {
			if nk.count == 1 {
				if !alreadySeen(nk.firstName) {
					if totalLoaded >= startServeMaxNarrowPostings {
						probeCompleted = true
						return StartServeResult{Fallback: true}, nil
					}
					totalLoaded++
					rec, err := spec.LoadByName(nk.firstName)
					if err != nil {
						setProbeErr(err)
						return StartServeResult{}, err
					}
					if rec == nil {
						probeCompleted = true
						return StartServeResult{Fallback: true}, nil
					}
					checkLoaded(rec)
				}
			} else {
				for _, name := range nk.names {
					if ctx != nil && ctx.Err() != nil {
						return StartServeResult{}, ctx.Err()
					}
					if alreadySeen(name) {
						continue
					}
					if totalLoaded >= startServeMaxNarrowPostings {
						probeCompleted = true
						return StartServeResult{Fallback: true}, nil
					}
					totalLoaded++
					rec, err := spec.LoadByName(name)
					if err != nil {
						setProbeErr(err)
						return StartServeResult{}, err
					}
					if rec == nil {
						probeCompleted = true
						return StartServeResult{Fallback: true}, nil
					}
					if !checkLoaded(rec) {
						break
					}
				}
			}
		} else {
			truncated := false
			usedIdx, rErr := spec.RangeByKey(nk.key, func(name string, load func() (*models.Mock, error)) bool {
				if ctx != nil && ctx.Err() != nil {
					loadErr = ctx.Err()
					return false
				}
				if alreadySeen(name) {
					return true
				}
				if totalLoaded >= startServeMaxNarrowPostings {
					truncated = true
					return false
				}
				totalLoaded++
				rec, err := load()
				if err != nil {
					loadErr = err
					return false
				}
				return checkLoaded(rec)
			})
			if loadErr != nil {
				setProbeErr(loadErr)
				return StartServeResult{}, loadErr
			}
			if rErr != nil {
				setProbeErr(rErr)
				return StartServeResult{}, rErr
			}
			if !usedIdx || truncated {
				probeCompleted = true
				return StartServeResult{Fallback: true}, nil
			}
		}
		if unreadableWHO {
			probeCompleted = true
			return StartServeResult{Fallback: true}, nil
		}
		if matchedCount >= 2 {
			probeCompleted = true
			probeAmbiguous = true
			return StartServeResult{Fallback: true}, nil
		}
	}

	probeCompleted = true
	if matchedCount != 1 || winner == nil {
		return StartServeResult{Fallback: true}, nil
	}

	// Step 3: Exactly one candidate left -> claim atomically and serve.
	if spec.Claim != nil {
		served, ok, err := spec.Claim(winner)
		if err != nil {
			return StartServeResult{}, err
		}
		if !ok {
			return StartServeResult{Fallback: true}, nil
		}
		if served != nil {
			winner = served
		}
	}
	return StartServeResult{Mock: winner, Hit: true}, nil
}

func appendLenPrefixed(b *strings.Builder, s string) {
	var numBuf [20]byte
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(s)), 10))
	b.WriteByte(':')
	b.WriteString(s)
}

func (idx *StartServeIndex) lookupProbeMemo(probeKey string) (ambiguous, fastNoMatch bool) {
	if idx == nil || idx.closed.Load() || probeKey == "" {
		return false, false
	}
	idx.mu.Lock()
	_, ambiguous = idx.ambiguousKeys[probeKey]
	if !ambiguous {
		_, fastNoMatch = idx.fastNoMatchKeys[probeKey]
	}
	idx.mu.Unlock()
	return ambiguous, fastNoMatch
}

func checkStartGuardKey(
	idx *StartServeIndex,
	key string,
	rangeByKey func(key string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error),
) (hasPostings, usedIdx bool, err error) {
	var startEpoch uint64
	if idx != nil {
		idx.mu.Lock()
		if !idx.closed.Load() {
			if v, ok := idx.guardHasPostings[key]; ok {
				idx.mu.Unlock()
				return v, true, nil
			}
			startEpoch = idx.epoch
		}
		idx.mu.Unlock()
	}
	found := false
	used, rErr := rangeByKey(key, func(_ string, _ func() (*models.Mock, error)) bool {
		found = true
		return false
	})
	if rErr != nil {
		return true, false, rErr
	}
	if !used {
		return true, false, nil
	}
	if idx != nil {
		idx.mu.Lock()
		if !idx.closed.Load() && idx.epoch == startEpoch {
			if idx.guardHasPostings == nil {
				idx.guardHasPostings = make(map[string]bool, 8)
			} else if len(idx.guardHasPostings) >= startServeMaxCachedEntries {
				clear(idx.guardHasPostings)
			}
			idx.guardHasPostings[key] = found
		}
		idx.mu.Unlock()
	}
	return found, true, nil
}

func buildStartProbeKey(shapeKey, exactKey string, keys, guardKeys []string, fastNoMatchWhenEmpty bool, liveWHO StartWHOSet) string {
	// Canonicalize key order without heap allocation for <=8 keys.
	var keyStack [8]string
	var orderedKeys []string
	if len(keys) <= len(keyStack) {
		orderedKeys = keyStack[:len(keys)]
		copy(orderedKeys, keys)
		for i := 1; i < len(orderedKeys); i++ {
			cur := orderedKeys[i]
			j := i - 1
			for j >= 0 && orderedKeys[j] > cur {
				orderedKeys[j+1] = orderedKeys[j]
				j--
			}
			orderedKeys[j+1] = cur
		}
	} else {
		orderedKeys = append([]string(nil), keys...)
		sort.Strings(orderedKeys)
	}

	// Canonicalize LiveWHO order so callers with different customer WHO never
	// share an ambiguous probe decision across the same (ShapeKey, Keys).
	var whoStack [8]StartWHOPlace
	var orderedWHO []StartWHOPlace
	if len(liveWHO.Places) <= len(whoStack) {
		orderedWHO = whoStack[:len(liveWHO.Places)]
		copy(orderedWHO, liveWHO.Places)
		// Insertion sort is stable: equal [] list paths keep their exact
		// occurrence order while distinct paths sort deterministically.
		for i := 1; i < len(orderedWHO); i++ {
			cur := orderedWHO[i]
			j := i - 1
			for j >= 0 && orderedWHO[j].Path > cur.Path {
				orderedWHO[j+1] = orderedWHO[j]
				j--
			}
			orderedWHO[j+1] = cur
		}
	} else {
		orderedWHO = append([]StartWHOPlace(nil), liveWHO.Places...)
		sort.SliceStable(orderedWHO, func(i, j int) bool {
			return orderedWHO[i].Path < orderedWHO[j].Path
		})
	}

	est := len(shapeKey) + len(exactKey) + 32
	for _, k := range orderedKeys {
		est += len(k) + 6
	}
	for _, gk := range guardKeys {
		est += len(gk) + 6
	}
	for _, p := range orderedWHO {
		est += len(p.Path) + len(p.Value) + 12
	}
	var b strings.Builder
	b.Grow(est)
	appendLenPrefixed(&b, shapeKey)
	b.WriteByte('|')
	appendLenPrefixed(&b, exactKey)
	var numBuf [20]byte
	b.WriteByte('|')
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(orderedKeys)), 10))
	b.WriteByte('|')
	for _, k := range orderedKeys {
		appendLenPrefixed(&b, k)
	}
	b.WriteByte('|')
	if fastNoMatchWhenEmpty {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	b.WriteByte('|')
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(guardKeys)), 10))
	b.WriteByte('|')
	for _, gk := range guardKeys {
		appendLenPrefixed(&b, gk)
	}
	b.WriteByte('|')
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(orderedWHO)), 10))
	b.WriteByte('|')
	for _, p := range orderedWHO {
		appendLenPrefixed(&b, p.Path)
		appendLenPrefixed(&b, p.Value)
	}
	return b.String()
}

func (idx *StartServeIndex) waitOrStartProbe(ctx context.Context, probeKey string) (fl *startServeFlight, startEpoch uint64, waited, ambig, fastNoMatch bool, err error) {
	for {
		idx.mu.Lock()
		if idx.closed.Load() {
			idx.mu.Unlock()
			return nil, 0, false, false, false, nil
		}
		if _, ok := idx.ambiguousKeys[probeKey]; ok {
			idx.mu.Unlock()
			return nil, 0, false, true, false, nil
		}
		if _, ok := idx.fastNoMatchKeys[probeKey]; ok {
			idx.mu.Unlock()
			return nil, 0, false, false, true, nil
		}
		if existing := idx.ambiguousFlights[probeKey]; existing != nil {
			idx.mu.Unlock()
			if ctx != nil {
				select {
				case <-existing.done:
				case <-ctx.Done():
					return nil, 0, true, false, false, ctx.Err()
				}
			} else {
				<-existing.done
			}
			if existing.aborted {
				continue
			}
			if existing.ambiguous {
				return nil, 0, true, true, false, nil
			}
			if existing.fastNoMatch {
				return nil, 0, true, false, true, nil
			}
			if memoAmbig, memoFast := idx.lookupProbeMemo(probeKey); memoAmbig || memoFast {
				return nil, 0, true, memoAmbig, memoFast, nil
			}
			if existing.err != nil {
				return nil, 0, true, false, false, existing.err
			}
			if existing.completed {
				return nil, 0, true, false, false, nil
			}
			// Previous leader aborted early (reset, panic, or ctx cancel);
			// elect one new leader instead of stampeding all waiting callers.
			continue
		}
		if idx.ambiguousFlights == nil {
			idx.ambiguousFlights = make(map[string]*startServeFlight, 8)
		}
		nf := &startServeFlight{done: make(chan struct{})}
		ep := idx.epoch
		idx.ambiguousFlights[probeKey] = nf
		idx.mu.Unlock()
		return nf, ep, false, false, false, nil
	}
}

func (idx *StartServeIndex) finishProbe(probeKey string, fl *startServeFlight, startEpoch uint64, completed, ambiguous, fastNoMatch bool, probeErr error) {
	if idx == nil || fl == nil {
		return
	}
	idx.mu.Lock()
	if idx.ambiguousFlights != nil && idx.ambiguousFlights[probeKey] == fl {
		delete(idx.ambiguousFlights, probeKey)
	}
	sameEpoch := !idx.closed.Load() && idx.epoch == startEpoch
	if sameEpoch && ambiguous {
		if idx.ambiguousKeys == nil {
			idx.ambiguousKeys = make(map[string]struct{}, 16)
		} else if len(idx.ambiguousKeys) >= startServeMaxCachedEntries {
			clear(idx.ambiguousKeys)
		}
		idx.ambiguousKeys[probeKey] = struct{}{}
	} else if sameEpoch && fastNoMatch {
		if idx.fastNoMatchKeys == nil {
			idx.fastNoMatchKeys = make(map[string]struct{}, 16)
		} else if len(idx.fastNoMatchKeys) >= startServeMaxCachedEntries {
			clear(idx.fastNoMatchKeys)
		}
		idx.fastNoMatchKeys[probeKey] = struct{}{}
	}
	if !fl.closed {
		if !completed && !ambiguous && !fastNoMatch && probeErr == nil {
			fl.aborted = true
		} else {
			fl.completed = completed
			fl.ambiguous = sameEpoch && ambiguous
			fl.fastNoMatch = sameEpoch && fastNoMatch
			fl.err = probeErr
		}
		fl.closeLocked()
	}
	idx.mu.Unlock()
}

// startWHOSetValid validates that a StartWHOSet is complete, every place has a
// non-empty valid UTF-8 NUL-free path and readable value <= 4096 bytes, and no
// non-list path appears twice (repeated list paths containing "[]" are allowed
// and matched in exact occurrence order).
func startWHOSetValid(set StartWHOSet) bool {
	ok, _ := startWHOSetCheck(set)
	return ok
}

func startWHOSetCheck(set StartWHOSet) (valid, hasListPath bool) {
	if !set.Complete {
		return false, false
	}
	n := len(set.Places)
	if n == 0 {
		return true, false
	}
	for i := 0; i < n; i++ {
		p := set.Places[i]
		if p.Path == "" || strings.IndexByte(p.Path, 0) >= 0 || !utf8.ValidString(p.Path) ||
			len(p.Value) > startServeMaxWHOValueBytes ||
			strings.IndexByte(p.Value, 0) >= 0 || !utf8.ValidString(p.Value) {
			return false, false
		}
		if strings.Contains(p.Path, "[]") {
			hasListPath = true
		}
	}
	if n <= 8 {
		for i := 0; i < n; i++ {
			if strings.Contains(set.Places[i].Path, "[]") {
				continue
			}
			for j := i + 1; j < n; j++ {
				if set.Places[i].Path == set.Places[j].Path {
					return false, false
				}
			}
		}
		return true, hasListPath
	}
	seen := make(map[string]struct{}, n)
	for _, p := range set.Places {
		if strings.Contains(p.Path, "[]") {
			continue
		}
		if _, dup := seen[p.Path]; dup {
			return false, false
		}
		seen[p.Path] = struct{}{}
	}
	return true, hasListPath
}

// startWHOAgree reports whether live and rec are BOTH readable/complete and
// agree byte-for-byte on every WHO place (same set of paths, identical values;
// repeated list paths containing "[]" are matched in exact occurrence order).
func startWHOAgree(live, rec StartWHOSet) bool {
	okL, listL := startWHOSetCheck(live)
	if !okL {
		return false
	}
	okR, listR := startWHOSetCheck(rec)
	if !okR || listL != listR {
		return false
	}
	if len(live.Places) != len(rec.Places) {
		return false
	}
	n := len(live.Places)
	if n == 0 {
		return true
	}
	if !listL {
		if n <= 8 {
			for i := 0; i < n; i++ {
				lp := live.Places[i]
				matched := false
				for j := 0; j < n; j++ {
					if rec.Places[j].Path == lp.Path {
						if rec.Places[j].Value != lp.Value {
							return false
						}
						matched = true
						break
					}
				}
				if !matched {
					return false
				}
			}
			return true
		}
		byPath := make(map[string]string, n)
		for _, rp := range rec.Places {
			byPath[rp.Path] = rp.Value
		}
		for _, lp := range live.Places {
			rv, ok := byPath[lp.Path]
			if !ok || rv != lp.Value {
				return false
			}
		}
		return true
	}
	// List paths may repeat: compare per-path value sequences in exact order.
	recSeqs := make(map[string][]string, n)
	for _, rp := range rec.Places {
		recSeqs[rp.Path] = append(recSeqs[rp.Path], rp.Value)
	}
	liveIdx := make(map[string]int, len(recSeqs))
	for _, lp := range live.Places {
		seq, ok := recSeqs[lp.Path]
		if !ok {
			return false
		}
		i := liveIdx[lp.Path]
		if i >= len(seq) || seq[i] != lp.Value {
			return false
		}
		liveIdx[lp.Path] = i + 1
	}
	for path, seq := range recSeqs {
		if liveIdx[path] != len(seq) {
			return false
		}
	}
	return true
}
