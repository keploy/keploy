package integrations

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// KeylessRequestKey is the internal index key used by FindExactAppStartDiskMock
// and RecordedSetKeyRanger to enumerate only the dedicated keyless recordings
// list of a keyed kind (models.HasRequestKeys(kind) == true, where a recording
// produced no non-empty models.RequestKeys). It begins with NUL and DiskMocks
// maps it to a separate namespace so it never collides with parser keys.
const KeylessRequestKey = "\x00keyless"

// RecordedSetKeyRanger is an optional MockMemDb capability that enumerates
// recordings of kind in the staged set matching any of keys
// (models.RequestKeys) in recorded order across on-disk stores (both per-test
// and session/unfiltered stores), agent-memory-only recordings, and resident
// views/trees, decoding only entries explicitly loaded by load(). Passing
// KeylessRequestKey enumerates only the dedicated keyless list for kind.
//
// self is the outer MockMemDb passed by the caller so structs that embed
// *MockManager and override RangeRecordedSet are never bypassed by method
// promotion. Every production MockMemDb wrapper MUST forward
// RangeRecordedSetByKeys. Note: scopedMockDb and roundScope forward without a
// worker filter, so the caller checks visibility before serving. usedIndex is
// false whenever any matching recording could be skipped (no complete key
// index for kind, empty keys, stale epoch/generation, later-pause recordings
// hidden at app start, or read error). Set-wide knowledge queries (existence
// checks, login/auth proofs, write-key sets) should prefer
// AllRecordedSetKeyRanger (RangeAllRecordedSetByKeys), which hides nothing at
// app start.
type RecordedSetKeyRanger interface {
	RangeRecordedSetByKeys(self MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error)
}

// AllRecordedSetKeyRanger is an optional MockMemDb capability for set-wide
// knowledge queries (database/user existence checks, login proofs, write-key
// sets) that enumerates EVERY recording of kind in the staged set matching any
// of keys across on-disk stores, agent-memory-only recordings, and resident
// views/trees -- hiding NOTHING at app start. Callers MUST NOT serve directly
// from RangeAllRecordedSetByKeys at app start without checking
// IsAppStartHidden.
type AllRecordedSetKeyRanger interface {
	RangeAllRecordedSetByKeys(self MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error)
}

// AllRecordedSetKeyFilteredRequestsOnlyRanger is an optional MockMemDb
// capability that enumerates recordings of kind in the complete staged set
// matching any of keys (requests-only, hiding nothing at app start), evaluating
// skipMeta against compact in-memory metadata BEFORE any disk read or gob
// decode.
type AllRecordedSetKeyFilteredRequestsOnlyRanger interface {
	RangeAllRecordedSetByKeysFilteredRequestsOnly(self MockMemDb, kind models.Kind, keys []string, skipMeta func(RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error)
}

// ErrNotAtAppStart is returned by RangeAppStartByKeys when the staging has
// already left app start (a test view is live). FindExactAppStartDiskMock
// returns (nil, nil) directly without falling back to an unkeyed
// RangeRecordedSet walk or logging an unkeyed-fallback warning.
var ErrNotAtAppStart = errors.New("app-start disk lookup: staging is no longer at app start")

// AppStartKeyRanger is an optional MockMemDb capability used exclusively by
// FindExactAppStartDiskMock during app start (before the first test). Unlike
// RecordedSetKeyRanger (which always enumerates the complete set including
// non-resident per-test recordings), RangeAppStartByKeys may skip non-resident
// per-test recordings belonging to tests before decoding and resolve resident
// copies in O(1) via the app-start residency map. Note: scopedMockDb and
// roundScope forward without a worker filter, so the caller checks visibility
// before serving.
type AppStartKeyRanger interface {
	RangeAppStartByKeys(self MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error)
}

// AppStartDiskClaimer is an optional MockMemDb capability that atomically
// verifies, admits (including off-heap entries behind an active bounded
// UnfilteredWindow), and marks an app-start recording used in one step.
//
// When unusedOnly is true, ClaimAppStartDiskMock succeeds (claimed=true,
// firstUse=true) ONLY if no prior or concurrent call has claimed mk yet; if
// another caller already claimed mk, it returns (false, false, false) so the
// caller continues walking to the next unused equal recording. If mk is not
// admissible at app start (for example a non-resident per-test recording
// belonging to a test), it returns (false, false, true). When unusedOnly is
// false (repeating the last equal recording after all unused copies are used),
// it marks mk through the normal door and returns (true, false, false) on
// acceptance.
type AppStartDiskClaimer interface {
	ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool)
}

// RangeRecordedSetByKeys calls db's key-indexed recorded-set ranger when
// implemented; usedIndex is false when db does not support complete keyed
// lookup for kind/keys or when any matching recording was hidden at app start.
func RangeRecordedSetByKeys(db MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error) {
	if db == nil || len(keys) == 0 {
		return false, nil
	}
	if r, ok := db.(RecordedSetKeyRanger); ok {
		return r.RangeRecordedSetByKeys(db, kind, keys, visit)
	}
	return false, nil
}

// RangeAllRecordedSetByKeys calls db's unfiltered key-indexed recorded-set
// ranger (AllRecordedSetKeyRanger) when implemented, hiding nothing at app
// start for set-wide knowledge queries (existence checks, login/auth proofs,
// write-key sets). Returns usedIndex=false when unsupported or drifted.
func RangeAllRecordedSetByKeys(db MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error) {
	if db == nil || len(keys) == 0 {
		return false, nil
	}
	if r, ok := db.(AllRecordedSetKeyRanger); ok {
		return r.RangeAllRecordedSetByKeys(db, kind, keys, visit)
	}
	return false, nil
}

// RangeAllRecordedSetByKeysFilteredRequestsOnly calls db's metadata-filtered,
// requests-only key-indexed recorded-set ranger when implemented, falling back
// to RangeAllRecordedSetByKeys otherwise.
func RangeAllRecordedSetByKeysFilteredRequestsOnly(db MockMemDb, kind models.Kind, keys []string, skipMeta func(RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error) {
	if db == nil || len(keys) == 0 {
		return false, nil
	}
	if r, ok := db.(AllRecordedSetKeyFilteredRequestsOnlyRanger); ok {
		return r.RangeAllRecordedSetByKeysFilteredRequestsOnly(db, kind, keys, skipMeta, visit)
	}
	return RangeAllRecordedSetByKeys(db, kind, keys, visit)
}

// RangeAppStartByKeys calls db's app-start-only keyed ranger when implemented,
// falling back to RangeRecordedSetByKeys on stores that implement only the
// general RecordedSetKeyRanger interface. Used exclusively by
// FindExactAppStartDiskMock before the first test.
func RangeAppStartByKeys(db MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error) {
	if db == nil || len(keys) == 0 {
		return false, nil
	}
	if r, ok := db.(AppStartKeyRanger); ok {
		return r.RangeAppStartByKeys(db, kind, keys, visit)
	}
	return RangeRecordedSetByKeys(db, kind, keys, visit)
}

// AppStartDiskLookup configures FindExactAppStartDiskMock.
//
// Caller rules (read before wiring any protocol parser):
//  1. Memory first: look for an UNUSED exact recording in memory first, then
//     call FindExactAppStartDiskMock, and only then repeat a used recording in
//     memory or fall back to a similar match. Returning (nil, nil) does not
//     prove that no equal recording exists. Note: a recording picked directly
//     from memory at app start also needs ClaimAppStartDiskMock(mk, true) when
//     concurrent connections may race for the same start-up recording, or
//     multiple callers can all pick the first copy (r1).
//  2. Full equality & tenant/login/database isolation: FindExactAppStartDiskMock
//     checks no login, database, or tenant itself. Equal MUST verify everything
//     that makes the call identical (full request, login/user, database, and
//     tenant), and for writes MUST exclude recordings that belong to a test
//     (session-tier recordings owned by a test may be visited).
//  3. RequestKey & Keys: always pass RequestKey as a hash/key of the full live
//     request INCLUDING login, database, and tenant (omitting them lets one
//     user's miss hide another user's recording). Pass Keys computed by the
//     same models.RequestKeys extractor used when recordings are indexed.
//  4. Concurrency: stores implementing AppStartDiskClaimer (MockManager,
//     heldScope, roundScope, scopedMockDb) claim unused recordings atomically
//     so concurrent calls receive distinct recordings for both reads and
//     writes. On custom stores without AppStartDiskClaimer, lookups are
//     serialized per store.
//  5. Shared read-only result & lazy payloads: treat the returned *models.Mock
//     as shared and read-only. For HTTP and MongoDB recordings whose response
//     payload may still be lazy/spilled on disk, materialize the response onto
//     a copy before using or mutating it.
//  6. Errors & non-start phases: an error means "unknown" -- continue with the
//     in-memory search and NEVER close the application's connection. In the
//     gap between tests, inside an open test, and in mock replay
//     (BeforeFirstTest == false), FindExactAppStartDiskMock always returns
//     (nil, nil) with no disk read. A closed backing store during a set
//     transition is treated as not found (nil, nil).
type AppStartDiskLookup struct {
	// Kind is the recording kind to search (models.GENERIC, models.HTTP,
	// models.MySQL, etc.).
	Kind models.Kind

	// Keys holds optional models.RequestKeys-compatible keys for the live
	// request. When non-empty and the store supports RecordedSetKeyRanger
	// (backed by DiskMocks.RangeKeys), only entries indexed under Keys are
	// visited in the store's own recorded order without a decode cap.
	//
	// When Keys is empty for a keyed kind (models.HasRequestKeys(Kind)), a
	// request without a key can only equal a recording without a key, so
	// FindExactAppStartDiskMock walks only the kind's dedicated keyless list
	// (KeylessRequestKey) without a decode cap and never decodes keyed entries.
	//
	// The maxUnkeyedAppStartDiskDecodes bound applies strictly when a store
	// itself does not support key-indexed lookup for a keyed kind, answering
	// not found with one warning per set/kind instead of scanning 100k entries.
	// Kinds without registered RequestKeys altogether walk their kind list
	// without a decode cap so no recording is ever swallowed.
	Keys []string

	// RequestKey uniquely identifies this full live request INCLUDING login,
	// database, and tenant (never a coarse route/command key shared by distinct
	// requests or distinct users) for the per-set miss memo so repeated
	// unrecorded start-up polls short-circuit in O(1) without re-scanning disk.
	// When empty, or when MatchKey is non-nil, miss memoization is disabled.
	RequestKey string

	// IndexKey optionally supplies the live request's exact-match lookup key
	// in the same key space as CandidateKey. When empty and CandidateKey is
	// set, RequestKey is used as the lookup key.
	IndexKey string

	// IndexScope optionally namespaces the per-set exact-key index when two
	// callers share the same Kind (for example HTTP/1.1 vs SQS on models.HTTP)
	// with different CandidateKey extractors.
	IndexScope string

	// CandidateKey optionally extracts a canonical exact-match key string from
	// a decoded candidate recording in the same key space as IndexKey (or
	// RequestKey when IndexKey is empty). Returning ("", false) places the
	// recording in a small unindexed tail so it is still visited and never
	// swallowed.
	//
	// When CandidateKey is set (and MatchKey is nil), FindExactAppStartDiskMock
	// builds a single-flight, WhenRestaged-released compact index of
	// (keyHash -> []name) ONCE per (set, kind, scope, candidatePC, keys)
	// without keeping any decoded *models.Mock values in memory. Subsequent
	// calls with novel keys miss in O(1) with zero disk decodes, and hits
	// decode only the matching candidate names in recorded order before
	// verifying full equality via Equal. Pass a package-level function for
	// CandidateKey (or set a distinct IndexScope when capturing caller-specific
	// state) so the index key stays deterministic across calls.
	CandidateKey func(candidate *models.Mock) (string, bool)

	// MatchKey is an optional cheap pre-decode check called with each
	// candidate's recording name BEFORE decoding the recording from disk.
	// Returning false skips decoding that candidate. Because MatchKey may vary
	// dynamically per call, setting MatchKey disables miss memoization.
	MatchKey func(name string) bool

	// Equal is the parser's own exact equality predicate over a decoded
	// candidate recording (required). It MUST check the full request as well as
	// login/user, database, and tenant, and for writes MUST exclude recordings
	// that belong to a test.
	Equal func(candidate *models.Mock) bool

	// IsRead reports whether this live call is a read/idempotent call.
	// When true, once every unused admissible equal recording has been used,
	// the last admissible equal recording in store order repeats and
	// skipped-test worker mocks remain eligible. When false (writes),
	// skipped-test worker mocks are always skipped and exhausted writes repeat
	// only when RepeatWriteAtStart is true.
	IsRead bool

	// RepeatWriteAtStart allows repeating the last admissible equal recording
	// in store order once all unused copies are used when called at app start
	// (before the first test), for protocols whose baseline repeats writes at
	// start.
	RepeatWriteAtStart bool

	// RepeatWriteInGap is the caller's gap-phase write-repeat policy flag kept
	// alongside RepeatWriteAtStart for uniform per-phase caller configuration.
	// FindExactAppStartDiskMock itself performs no disk lookup in the gap
	// between tests (it returns nil immediately when !BeforeFirstTest).
	RepeatWriteInGap bool

	// Logger optionally logs warnings on disk read errors or bounded unkeyed
	// fallbacks, and the debug trace ("answered from disk at the start: NAME")
	// when the store accepts the consumed hit. Read errors are also returned.
	Logger *zap.Logger
}

const (
	maxAppStartMissMemoEntries    = 8192
	maxUnkeyedAppStartDiskDecodes = 1024
	maxAppStartExactIndexEntries  = 65536
)

type appStartDiskMissSlot struct{}
type appStartExactIndexSlot struct{}

// appStartExactHash is a 128-bit SHA-256 prefix of a canonical exact key.
type appStartExactHash [2]uint64

func hashAppStartExactKey(key string) appStartExactHash {
	sum := sha256.Sum256([]byte(key))
	return appStartExactHash{
		binary.LittleEndian.Uint64(sum[0:8]),
		binary.LittleEndian.Uint64(sum[8:16]),
	}
}

type appStartExactIndexKey struct {
	gen         appStartDiskGenKey
	kind        models.Kind
	scope       string
	candidatePC uintptr
	lookupKeys  string
}

type appStartExactIndex struct {
	byHash    map[appStartExactHash][]string
	unindexed []string
	total     int
}

type appStartExactBuildFlight struct {
	done        chan struct{}
	idx         *appStartExactIndex
	ok          bool
	notAtStart  bool
	storeClosed bool
	err         error
}

type appStartExactIndexCache struct {
	mu           sync.Mutex
	gen          appStartDiskGenKey
	indexes      map[appStartExactIndexKey]*appStartExactIndex
	unindexable  map[appStartExactIndexKey]struct{}
	inflight     map[appStartExactIndexKey]*appStartExactBuildFlight
	totalEntries int
}

func canonicalAppStartLookupKeys(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	if len(keys) == 1 {
		return keys[0]
	}
	cp := make([]string, len(keys))
	copy(cp, keys)
	sort.Strings(cp)
	var b strings.Builder
	for i, k := range cp {
		if i > 0 && k == cp[i-1] {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(0)
		}
		b.WriteString(k)
	}
	return b.String()
}

func (c *appStartExactIndexCache) invalidate(root MockMemDb) bool {
	cur, ok := appStartDiskSetGen(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !ok || cur.gen == 0 || !KeptGeneration(cur.gen) || cur != c.gen {
		c.gen = appStartDiskGenKey{}
		c.indexes = nil
		c.unindexable = nil
		c.totalEntries = 0
		return true
	}
	return len(c.indexes) == 0 && len(c.unindexable) == 0
}

func (c *appStartExactIndexCache) arm(root MockMemDb) {
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(root, appStartExactIndexSlot{}, func() {
		if !c.invalidate(root) && !inArm.Load() {
			c.arm(root)
		}
	})
	inArm.Store(false)
	c.invalidate(root)
}

func (c *appStartExactIndexCache) getOrBuild(
	root MockMemDb,
	db MockMemDb,
	setGen appStartDiskGenKey,
	opts AppStartDiskLookup,
	lookupKeys []string,
) (idx *appStartExactIndex, ok bool, notAtStart bool, storeClosed bool, err error) {
	idxKey := appStartExactIndexKey{
		gen:         setGen,
		kind:        opts.Kind,
		scope:       opts.IndexScope,
		candidatePC: reflect.ValueOf(opts.CandidateKey).Pointer(),
		lookupKeys:  canonicalAppStartLookupKeys(lookupKeys),
	}

	c.mu.Lock()
	if c.gen == setGen {
		if c.indexes != nil {
			if hit, exists := c.indexes[idxKey]; exists {
				c.mu.Unlock()
				return hit, true, false, false, nil
			}
		}
		if c.unindexable != nil {
			if _, skip := c.unindexable[idxKey]; skip {
				c.mu.Unlock()
				return nil, false, false, false, nil
			}
		}
	}
	if c.inflight != nil {
		if fl, exists := c.inflight[idxKey]; exists {
			c.mu.Unlock()
			<-fl.done
			return fl.idx, fl.ok, fl.notAtStart, fl.storeClosed, fl.err
		}
	}
	if c.inflight == nil {
		c.inflight = make(map[appStartExactIndexKey]*appStartExactBuildFlight)
	}
	fl := &appStartExactBuildFlight{done: make(chan struct{})}
	c.inflight[idxKey] = fl
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.inflight, idxKey)
		c.mu.Unlock()
		close(fl.done)
	}()

	built, complete, bNotAtStart, bStoreClosed, bErr := buildAppStartExactIndex(db, opts, lookupKeys)
	fl.notAtStart = bNotAtStart
	fl.storeClosed = bStoreClosed
	fl.err = bErr
	if bNotAtStart || bStoreClosed || bErr != nil {
		return nil, false, bNotAtStart, bStoreClosed, bErr
	}

	// Re-verify generation before publishing so a concurrent restage never
	// attaches or serves an index built from a previous set generation.
	if curGen, okGen := appStartDiskSetGen(db); !okGen || curGen != setGen || !KeptGeneration(curGen.gen) {
		return nil, false, false, false, nil
	}

	if !complete || built == nil {
		// Remember deterministic unindexable states (cap exceeded, anonymous
		// recording, unkeyed cap cut, or store without whole-set walk) for this
		// generation so subsequent calls do not rebuild and discard on every
		// lookup. Transient read errors above are never memoized here.
		c.mu.Lock()
		if c.gen != setGen {
			c.gen = setGen
			c.indexes = make(map[appStartExactIndexKey]*appStartExactIndex)
			c.unindexable = make(map[appStartExactIndexKey]struct{})
			c.totalEntries = 0
		}
		if c.unindexable == nil {
			c.unindexable = make(map[appStartExactIndexKey]struct{})
		}
		if len(c.unindexable) < 64 {
			c.unindexable[idxKey] = struct{}{}
		}
		c.mu.Unlock()
		c.arm(root)
		return nil, false, false, false, nil
	}

	c.mu.Lock()
	if c.gen != setGen {
		c.gen = setGen
		c.indexes = make(map[appStartExactIndexKey]*appStartExactIndex)
		c.unindexable = nil
		c.totalEntries = 0
	}
	if c.indexes == nil {
		c.indexes = make(map[appStartExactIndexKey]*appStartExactIndex)
	}
	if c.totalEntries+built.total > maxAppStartExactIndexEntries {
		clear(c.indexes)
		c.totalEntries = 0
	}
	if built.total <= maxAppStartExactIndexEntries {
		c.indexes[idxKey] = built
		c.totalEntries += built.total
	}
	c.mu.Unlock()
	c.arm(root)

	fl.idx = built
	fl.ok = true
	return built, true, false, false, nil
}

func buildAppStartExactIndex(
	db MockMemDb,
	opts AppStartDiskLookup,
	lookupKeys []string,
) (idx *appStartExactIndex, complete bool, notAtStart bool, storeClosed bool, err error) {
	byHash := make(map[appStartExactHash][]string)
	var unindexed []string
	seen := make(map[string]struct{})
	total := 0
	hasAnonymous := false
	capped := false
	unkeyedMode := false
	unkeyedDecodes := 0
	unkeyedCapped := false
	var readErr error

	buildVisit := func(name string, load func() (*models.Mock, error)) bool {
		if name == "" {
			hasAnonymous = true
			return false
		}
		if _, dup := seen[name]; dup {
			return true
		}
		seen[name] = struct{}{}
		if unkeyedMode {
			if unkeyedDecodes >= maxUnkeyedAppStartDiskDecodes {
				unkeyedCapped = true
				return false
			}
			unkeyedDecodes++
		}
		mk, lerr := load()
		if lerr != nil {
			if isAppStartStoreClosedErr(lerr) {
				storeClosed = true
				return false
			}
			readErr = fmt.Errorf("app-start disk lookup %s (%s): %w", opts.Kind, name, lerr)
			if opts.Logger != nil {
				opts.Logger.Warn("app-start disk lookup hit a read error",
					zap.String("kind", string(opts.Kind)),
					zap.String("mock", name),
					zap.Error(lerr))
			}
			return false
		}
		if mk == nil || mk.Kind != opts.Kind {
			return true
		}
		total++
		if total > maxAppStartExactIndexEntries {
			capped = true
			return false
		}
		if ck, okCK := opts.CandidateKey(mk); okCK && ck != "" {
			h := hashAppStartExactKey(ck)
			byHash[h] = append(byHash[h], name)
		} else {
			unindexed = append(unindexed, name)
		}
		return true
	}

	usedIndex := false
	whole := false
	if len(lookupKeys) > 0 {
		var rerr error
		usedIndex, rerr = RangeAppStartByKeys(db, opts.Kind, lookupKeys, buildVisit)
		if errors.Is(rerr, ErrNotAtAppStart) {
			return nil, false, true, false, nil
		}
		if storeClosed || isAppStartStoreClosedErr(rerr) {
			return nil, false, false, true, nil
		}
		if readErr != nil {
			return nil, false, false, false, readErr
		}
		if rerr != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("app-start keyed disk lookup hit a read error",
					zap.String("kind", string(opts.Kind)),
					zap.Error(rerr))
			}
			return nil, false, false, false, rerr
		}
		whole = usedIndex
	}
	if !usedIndex && !hasAnonymous && !capped && !storeClosed && readErr == nil {
		// Discard any partial state from an incomplete RangeAppStartByKeys walk
		// before building from RangeRecordedSetForAppStart.
		byHash = make(map[appStartExactHash][]string)
		unindexed = nil
		seen = make(map[string]struct{})
		total = 0
		unkeyedMode = models.HasRequestKeys(opts.Kind)
		var rerr error
		whole, rerr = RangeRecordedSetForAppStart(db, opts.Kind, buildVisit)
		if storeClosed || isAppStartStoreClosedErr(rerr) {
			return nil, false, false, true, nil
		}
		if readErr != nil {
			return nil, false, false, false, readErr
		}
		if rerr != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("app-start disk lookup hit a read error",
					zap.String("kind", string(opts.Kind)),
					zap.Error(rerr))
			}
			return nil, false, false, false, rerr
		}
	}
	if !whole || unkeyedCapped || hasAnonymous || capped {
		return nil, false, false, false, nil
	}
	return &appStartExactIndex{
		byHash:    byHash,
		unindexed: unindexed,
		total:     total,
	}, true, false, false, nil
}

type appStartDiskGenKey struct {
	src uint8
	gen uint64
}

type appStartDiskMissKey struct {
	gen     appStartDiskGenKey
	poolRev uint64
	isRead  bool
	repeat  bool
	kind    models.Kind
	reqKey  string
}

type appStartDiskMissCache struct {
	mu            sync.Mutex
	gen           appStartDiskGenKey
	misses        map[appStartDiskMissKey]struct{}
	unkeyedWarned map[models.Kind]bool
	fallbackMu    sync.Mutex
}

func (c *appStartDiskMissCache) hasMiss(key appStartDiskMissKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != key.gen || c.misses == nil {
		return false
	}
	_, ok := c.misses[key]
	return ok
}

func (c *appStartDiskMissCache) recordMiss(key appStartDiskMissKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != key.gen {
		c.gen = key.gen
		c.misses = make(map[appStartDiskMissKey]struct{})
		c.unkeyedWarned = nil
	}
	if c.misses == nil {
		c.misses = make(map[appStartDiskMissKey]struct{})
	}
	if len(c.misses) >= maxAppStartMissMemoEntries {
		clear(c.misses)
	}
	c.misses[key] = struct{}{}
}

func (c *appStartDiskMissCache) markUnkeyedCapWarned(gen appStartDiskGenKey, kind models.Kind) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		c.gen = gen
		c.misses = nil
		c.unkeyedWarned = nil
	}
	if c.unkeyedWarned == nil {
		c.unkeyedWarned = make(map[models.Kind]bool)
	}
	if c.unkeyedWarned[kind] {
		return false
	}
	c.unkeyedWarned[kind] = true
	return true
}

func (c *appStartDiskMissCache) invalidate(root MockMemDb) bool {
	cur, ok := appStartDiskSetGen(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !ok || cur.gen == 0 || !KeptGeneration(cur.gen) || cur != c.gen {
		c.gen = appStartDiskGenKey{}
		c.misses = nil
		c.unkeyedWarned = nil
		return true
	}
	return len(c.misses) == 0 && len(c.unkeyedWarned) == 0
}

func (c *appStartDiskMissCache) arm(root MockMemDb) {
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(root, appStartDiskMissSlot{}, func() {
		if !c.invalidate(root) && !inArm.Load() {
			c.arm(root)
		}
	})
	inArm.Store(false)
	c.invalidate(root)
}

func appStartDiskSetGen(db MockMemDb) (appStartDiskGenKey, bool) {
	if gen, ok := RecordedSetGenOf(db); ok && gen != 0 {
		return appStartDiskGenKey{src: 1, gen: gen}, true
	}
	if ep, ok := StagingEpochOf(db); ok && ep != 0 {
		return appStartDiskGenKey{src: 2, gen: ep}, true
	}
	return appStartDiskGenKey{}, false
}

// appStartDiskMemoRequestKey returns the miss-memo key only when the caller
// supplied an explicit full-request RequestKey and no dynamic MatchKey filter.
// Coarse index Keys (opts.Keys) are never used as a memo key because distinct
// requests frequently share the same index key.
func appStartDiskMemoRequestKey(opts AppStartDiskLookup) string {
	if opts.RequestKey == "" || opts.MatchKey != nil {
		return ""
	}
	return opts.RequestKey
}

func isAppStartMockUsed(db MockMemDb, name string) bool {
	if name == "" {
		return false
	}
	return IsOutsidePoolUsed(db, name) || OutsideUsedBetween(db, name)
}

func isAppStartStoreClosedErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrClosed) {
		return true
	}
	return strings.Contains(err.Error(), "disk mocks: store closed")
}

// FindExactAppStartDiskMock searches the staged set (including recordings kept
// on disk by exact staging or behind an active bounded UnfilteredWindow) for an
// exact match to an app-start call (strictly before the first test). In the gap
// between tests, inside an open test, and in mock replay
// (BeforeFirstTest == false), it returns (nil, nil) immediately with no disk
// lookup.
//
// It follows the store's own recorded order within each store, atomically
// claiming the first unused admissible equal recording (stopping early on the
// first accepted unused hit). Non-resident per-test recordings belonging to
// tests are never admitted at app start and never exhaust retries or hide
// later admissible recordings. Once all unused admissible equal recordings have
// been used, reads (IsRead == true) or phase-permitted start-up writes
// (RepeatWriteAtStart) repeat the last admissible equal recording in store
// order; other exhausted writes return (nil, nil).
//
// When the store supports RecordedSetKeyRanger and Keys is non-empty, only
// entries indexed under Keys are visited. When a store cannot perform keyed
// lookup, the unkeyed RangeRecordedSet fallback is strictly bounded to
// maxUnkeyedAppStartDiskDecodes decodes and answers not found with one warning
// per set/kind rather than scanning 100k recordings per call.
//
// Every hit is consumed through the store's normal door (AppStartDiskClaimer /
// MarkMockAsUsed), which records outside usage order and flags the recording as
// used so --remove-unused-mocks retains it. Clean misses (no read error, no
// closed store, no unkeyed cap cut, no equal match, and no policy-filtered
// skip) are memoized per store, set generation, outside revision, read/repeat
// flags, kind, and explicit full-request key. A closed backing store returns
// (nil, nil) without memoization; any other read error is logged (when Logger
// != nil), never memoized as a miss, and returned (callers treat errors as
// "unknown" and never close the application's connection).
func FindExactAppStartDiskMock(db MockMemDb, opts AppStartDiskLookup) (*models.Mock, error) {
	if db == nil || opts.Kind == "" || opts.Equal == nil {
		return nil, nil
	}
	if !OutsideTestView(db) {
		return nil, nil
	}
	// In the gap between tests (after the first test has started) and in mock
	// replay, BeforeFirstTest is false; perform no disk lookup.
	if !MarkCallRound(db).BeforeFirstTest() {
		return nil, nil
	}

	root := unwrapRootMockMemDb(db)
	setGen, hasSetGen := appStartDiskSetGen(db)
	if hasSetGen && !KeptGeneration(setGen.gen) {
		return nil, nil
	}
	poolRev, hasPoolRev := OutsidePoolRevision(db, opts.Kind)
	repeat := opts.IsRead || opts.RepeatWriteAtStart
	memoReqKey := appStartDiskMemoRequestKey(opts)

	var cache *appStartDiskMissCache
	if root != nil && hasSetGen && setGen.gen != 0 {
		if v, ok := Keep(root, appStartDiskMissSlot{}, func() any { return &appStartDiskMissCache{} }); ok {
			if c, ok := v.(*appStartDiskMissCache); ok && c != nil {
				cache = c
			}
		}
	}

	canMemo := false
	var missKey appStartDiskMissKey
	if memoReqKey != "" && cache != nil && (!hasPoolRev || KeptGeneration(poolRev)) {
		canMemo = true
		missKey = appStartDiskMissKey{
			gen:     setGen,
			poolRev: poolRev,
			isRead:  opts.IsRead,
			repeat:  repeat,
			kind:    opts.Kind,
			reqKey:  memoReqKey,
		}
		if cache.hasMiss(missKey) {
			return nil, nil
		}
	}

	var lookupKeys []string
	for _, k := range opts.Keys {
		if k != "" {
			lookupKeys = append(lookupKeys, k)
		}
	}
	if len(lookupKeys) == 0 && models.HasRequestKeys(opts.Kind) {
		lookupKeys = []string{KeylessRequestKey}
	}

	// Single-flight compact exact-key index fast path: when CandidateKey is
	// provided (and no dynamic MatchKey filter is active), build a compact
	// (keyHash -> []name) index ONCE per (set, kind, scope, candidatePC, keys)
	// without keeping any decoded *models.Mock in memory. Novel live keys miss
	// in O(1) with zero disk decodes; hits filter visit to matched names before
	// decoding so answers and recorded order remain 100% identical.
	var indexedOnlyName string
	var indexedAllowed map[string]struct{}
	indexedFilterActive := false
	liveIndexKey := opts.IndexKey
	if liveIndexKey == "" {
		liveIndexKey = opts.RequestKey
	}
	if opts.CandidateKey != nil && opts.MatchKey == nil && liveIndexKey != "" &&
		root != nil && hasSetGen && setGen.gen != 0 {
		if v, okKeep := Keep(root, appStartExactIndexSlot{}, func() any { return &appStartExactIndexCache{} }); okKeep {
			if idxCache, okCast := v.(*appStartExactIndexCache); okCast && idxCache != nil {
				exactIdx, okIdx, notAtStart, idxClosed, idxErr := idxCache.getOrBuild(root, db, setGen, opts, lookupKeys)
				if notAtStart || idxClosed {
					return nil, nil
				}
				if idxErr != nil {
					return nil, idxErr
				}
				if okIdx && exactIdx != nil {
					bucket := exactIdx.byHash[hashAppStartExactKey(liveIndexKey)]
					matchCount := len(bucket) + len(exactIdx.unindexed)
					if matchCount == 0 {
						return nil, nil
					}
					indexedFilterActive = true
					if matchCount == 1 {
						if len(bucket) == 1 {
							indexedOnlyName = bucket[0]
						} else {
							indexedOnlyName = exactIdx.unindexed[0]
						}
					} else {
						indexedAllowed = make(map[string]struct{}, matchCount)
						for _, n := range bucket {
							indexedAllowed[n] = struct{}{}
						}
						for _, n := range exactIdx.unindexed {
							indexedAllowed[n] = struct{}{}
						}
					}
				}
			}
		}
	}

	var skippedLiveClaim bool
	defer func() {
		if skippedLiveClaim {
			InvalidateStartHerdMissKind(db, opts.Kind)
		}
	}()

	claimer, hasClaimer := db.(AppStartDiskClaimer)
	if !hasClaimer && cache != nil {
		// Serialize scan-and-mark on custom MockMemDb implementations that do
		// not provide an atomic AppStartDiskClaimer door.
		cache.fallbackMu.Lock()
		defer cache.fallbackMu.Unlock()
	}

	spentReader, hasSpent := db.(StagingGenerations)
	bootOfferedArmed := false

	claimCandidate := func(cand *models.Mock, unusedOnly bool) (claimed, refused bool) {
		if cand == nil {
			return false, true
		}
		if hasClaimer {
			ok, _, ref := claimer.ClaimAppStartDiskMock(cand, unusedOnly)
			return ok, ref
		}
		if unusedOnly && isAppStartMockUsed(db, cand.Name) {
			return false, false
		}
		if db.MarkMockAsUsed(*cand) {
			return true, false
		}
		if !bootOfferedArmed {
			bootOfferedArmed = true
			if _, _, ok := OutsideTestPool(db, opts.Kind); ok && db.MarkMockAsUsed(*cand) {
				return true, false
			}
		}
		if !ConsumeRefused(db, cand.Name) {
			return true, false
		}
		return false, true
	}

	var claimedHit *models.Mock
	var lastUsed *models.Mock
	foundAnyEqual := false
	skippedByPolicy := false
	anyRefused := false
	unkeyedMode := false
	unkeyedDecodes := 0
	unkeyedCapped := false
	storeClosed := false
	var readErr error

	visit := func(name string, load func() (*models.Mock, error)) bool {
		if name != "" {
			if indexedFilterActive {
				if indexedOnlyName != "" {
					if name != indexedOnlyName {
						return true
					}
				} else if _, okAllowed := indexedAllowed[name]; !okAllowed {
					return true
				}
			}
			if opts.MatchKey != nil && !opts.MatchKey(name) {
				return true
			}
			if hasSpent && spentReader.MockSpent(name) {
				return true
			}
			if !opts.IsRead && IsSkippedWorkerMock(db, name) {
				skippedByPolicy = true
				return true
			}
			if !repeat && isAppStartMockUsed(db, name) {
				skippedByPolicy = true
				return true
			}
		}
		if unkeyedMode {
			if unkeyedDecodes >= maxUnkeyedAppStartDiskDecodes {
				unkeyedCapped = true
				return false
			}
			unkeyedDecodes++
		}
		mk, lerr := load()
		if lerr != nil {
			if isAppStartStoreClosedErr(lerr) {
				storeClosed = true
				return false
			}
			readErr = fmt.Errorf("app-start disk lookup %s (%s): %w", opts.Kind, name, lerr)
			if opts.Logger != nil {
				opts.Logger.Warn("app-start disk lookup hit a read error",
					zap.String("kind", string(opts.Kind)),
					zap.String("mock", name),
					zap.Error(lerr))
			}
			return false
		}
		if mk == nil || mk.Kind != opts.Kind {
			return true
		}
		mName := mk.Name
		if mName == "" {
			mName = name
		}
		if mName != "" && mName != name {
			if hasSpent && spentReader.MockSpent(mName) {
				return true
			}
			if !opts.IsRead && IsSkippedWorkerMock(db, mName) {
				skippedByPolicy = true
				return true
			}
			if !repeat && isAppStartMockUsed(db, mName) {
				skippedByPolicy = true
				return true
			}
		}
		if !opts.Equal(mk) {
			return true
		}
		foundAnyEqual = true
		if !isAppStartMockUsed(db, mName) {
			ok, refused := claimCandidate(mk, true)
			if ok {
				claimedHit = mk
				return false
			}
			if refused {
				// Non-admissible recording (for example a non-resident per-test
				// recording belonging to a test): keep walking rather than
				// exhausting retries or discarding lastUsed.
				anyRefused = true
				return true
			}
			// Another concurrent call just claimed mk; treat it as used and
			// continue walking to the next unused equal recording, and
			// invalidate start-herd misses for opts.Kind once locks release so
			// this call cannot share a miss while the rival claim may still
			// fail and release mk.
			skippedLiveClaim = true
			if repeat {
				lastUsed = mk
			}
			return true
		}
		if repeat {
			lastUsed = mk
		}
		return true
	}

	usedIndex := false
	whole := false
	if len(lookupKeys) > 0 {
		var err error
		usedIndex, err = RangeAppStartByKeys(db, opts.Kind, lookupKeys, visit)
		if errors.Is(err, ErrNotAtAppStart) {
			return nil, nil
		}
		if storeClosed || isAppStartStoreClosedErr(err) {
			return nil, nil
		}
		if readErr != nil {
			return nil, readErr
		}
		if err != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("app-start keyed disk lookup hit a read error",
					zap.String("kind", string(opts.Kind)),
					zap.Error(err))
			}
			return nil, err
		}
		whole = usedIndex
	}
	if !usedIndex && claimedHit == nil {
		// Apply the 1,024 decode bound strictly when the store itself does
		// not support key-indexed lookup for a keyed kind. Kinds without
		// registered RequestKeys altogether have no key index and walk
		// their kind list without a bound so no recording is swallowed.
		unkeyedMode = models.HasRequestKeys(opts.Kind)
		var err error
		whole, err = RangeRecordedSetForAppStart(db, opts.Kind, visit)
		if storeClosed || isAppStartStoreClosedErr(err) {
			return nil, nil
		}
		if readErr != nil {
			return nil, readErr
		}
		if err != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("app-start disk lookup hit a read error",
					zap.String("kind", string(opts.Kind)),
					zap.Error(err))
			}
			return nil, err
		}
		if unkeyedCapped {
			shouldWarn := true
			if cache != nil {
				shouldWarn = cache.markUnkeyedCapWarned(setGen, opts.Kind)
				if shouldWarn {
					cache.arm(root)
				}
			}
			if shouldWarn && opts.Logger != nil {
				opts.Logger.Warn("app-start disk lookup stopped unkeyed fallback walk at decode bound; store does not support key-indexed lookup",
					zap.String("kind", string(opts.Kind)),
					zap.Int("decodeBound", maxUnkeyedAppStartDiskDecodes))
			}
		}
	}

	if claimedHit != nil {
		if opts.Logger != nil {
			opts.Logger.Debug("answered from disk at the start: "+claimedHit.Name,
				zap.String("kind", string(opts.Kind)),
				zap.String("mock", claimedHit.Name))
		}
		return claimedHit, nil
	}

	if repeat && lastUsed != nil {
		if ok, _ := claimCandidate(lastUsed, false); ok {
			if opts.Logger != nil {
				opts.Logger.Debug("answered from disk at the start: "+lastUsed.Name,
					zap.String("kind", string(opts.Kind)),
					zap.String("mock", lastUsed.Name))
			}
			return lastUsed, nil
		}
	}

	if whole && !unkeyedCapped && !foundAnyEqual && !skippedByPolicy && !anyRefused && canMemo && cache != nil {
		// Re-verify generation before memoizing so a concurrent restage
		// never poisons the new generation's miss cache.
		if curGen, ok := appStartDiskSetGen(db); ok && curGen == setGen && KeptGeneration(curGen.gen) {
			cache.recordMiss(missKey)
			cache.arm(root)
		}
	}
	return nil, nil
}
