package integrations

import (
	"fmt"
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
// recordings of kind matching any of keys (models.RequestKeys) in the store's
// own recorded order across on-disk stores (DiskMocks.RangeKeys) and resident
// trees, decoding only entries explicitly loaded by load(). Passing
// KeylessRequestKey enumerates only the dedicated keyless list for kind.
//
// self is the outer MockMemDb passed by the caller so structs that embed
// *MockManager and override RangeRecordedSet are never bypassed by method
// promotion. Every production MockMemDb wrapper MUST forward
// RangeRecordedSetByKeys so 100k-recording stores never fall back to the
// bounded unkeyed RangeRecordedSet walk. usedIndex is false when no key index
// is available for kind or keys is empty.
type RecordedSetKeyRanger interface {
	RangeRecordedSetByKeys(self MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error)
}

// RangeRecordedSetByKeys calls db's key-indexed recorded-set ranger when
// implemented; usedIndex is false when db does not support keyed lookup for
// kind/keys.
func RangeRecordedSetByKeys(db MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (usedIndex bool, err error) {
	if db == nil || len(keys) == 0 {
		return false, nil
	}
	if r, ok := db.(RecordedSetKeyRanger); ok {
		return r.RangeRecordedSetByKeys(db, kind, keys, visit)
	}
	return false, nil
}

// AppStartDiskLookup configures FindExactAppStartDiskMock.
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

	// RequestKey uniquely identifies this full live request (never a coarse
	// route/command key shared by distinct requests) for the per-set miss memo
	// so repeated unrecorded start-up polls short-circuit in O(1) without
	// re-scanning disk. When empty, or when MatchKey is non-nil, miss
	// memoization is disabled for this call.
	RequestKey string

	// MatchKey is an optional cheap pre-decode check called with each
	// candidate's recording name BEFORE decoding the recording from disk.
	// Returning false skips decoding that candidate. Because MatchKey may vary
	// dynamically per call, setting MatchKey disables miss memoization.
	MatchKey func(name string) bool

	// Equal is the parser's own exact equality predicate over a decoded
	// candidate recording (required).
	Equal func(candidate *models.Mock) bool

	// IsRead reports whether this live call is a read/idempotent call.
	// When true, once every unused equal recording has been used, the last
	// equal recording in store order repeats and skipped-test worker mocks
	// remain eligible. When false (writes), skipped-test worker mocks are
	// always skipped and exhausted writes repeat only when permitted for the
	// active phase (RepeatWriteAtStart / RepeatWriteInGap).
	IsRead bool

	// RepeatWriteAtStart allows repeating the last equal recording in store
	// order once all unused copies are used when called at app start (before
	// the first test), for protocols whose baseline repeats writes at start.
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
	maxAppStartConsumeRetries     = 4
	maxUnkeyedAppStartDiskDecodes = 1024
)

type appStartDiskMissSlot struct{}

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

// FindExactAppStartDiskMock searches the staged set (including recordings kept
// on disk by exact staging) for an exact match to an app-start call (before
// the first test). In the gap between tests or inside an open test, it returns
// (nil, nil) immediately with no disk lookup.
//
// It strictly follows the store's own recorded order (never imposing a
// separate sort), returning the first unused equal recording (stopping early
// on the first unused hit). Once all equal recordings have been used, reads
// (IsRead == true) or phase-permitted start-up writes (RepeatWriteAtStart)
// repeat the last equal recording in store order; other exhausted writes
// return (nil, nil).
//
// When the store supports RecordedSetKeyRanger and Keys is non-empty, only
// entries indexed under Keys are visited. When a store cannot perform keyed
// lookup, the unkeyed RangeRecordedSet fallback is strictly bounded to
// maxUnkeyedAppStartDiskDecodes decodes and answers not found with one warning
// per set/kind rather than scanning 100k recordings per call.
//
// Every hit is consumed through the store's normal door (MarkMockAsUsed, which
// resolves and admits app-start disk hits through resolveAppStartDiskMock,
// records outside usage order, and flags the recording as used so
// --remove-unused-mocks retains it). Clean misses (no read error, no unkeyed
// cap cut, no equal match, and no policy-filtered skip) are memoized per
// store, set generation, outside revision, read/repeat flags, kind, and explicit
// full-request key. Any read error is logged (when Logger != nil), never
// memoized as a miss, and returned.
func FindExactAppStartDiskMock(db MockMemDb, opts AppStartDiskLookup) (*models.Mock, error) {
	if db == nil || opts.Kind == "" || opts.Equal == nil {
		return nil, nil
	}
	if !OutsideTestView(db) {
		return nil, nil
	}
	// In the gap between tests (after the first test has started), staged and
	// worker recordings are already in memory (OutsideTestPool) and
	// resolveAppStartDiskMock does not admit unstaged disk recordings; perform
	// no disk lookup in the gap.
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

	spentReader, hasSpent := db.(StagingGenerations)
	var refused map[string]struct{}
	bootOfferedArmed := false

	for attempt := 0; attempt < maxAppStartConsumeRetries; attempt++ {
		var firstUnused *models.Mock
		var lastUsed *models.Mock
		foundAnyEqual := false
		skippedByPolicy := false
		unkeyedMode := false
		unkeyedDecodes := 0
		unkeyedCapped := false
		var readErr error

		visit := func(name string, load func() (*models.Mock, error)) bool {
			if name != "" {
				if refused != nil {
					if _, skip := refused[name]; skip {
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
				if refused != nil {
					if _, skip := refused[mName]; skip {
						return true
					}
				}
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
				firstUnused = mk
				// Store yields in recorded order; stop immediately on the first
				// unused equal recording without decoding later entries.
				return false
			}
			if repeat {
				lastUsed = mk
			}
			return true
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

		usedIndex := false
		whole := false
		if len(lookupKeys) > 0 {
			var err error
			usedIndex, err = RangeRecordedSetByKeys(db, opts.Kind, lookupKeys, visit)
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
		if !usedIndex {
			// Apply the 1,024 decode bound strictly when the store itself does
			// not support key-indexed lookup for a keyed kind. Kinds without
			// registered RequestKeys altogether have no key index and walk
			// their kind list without a bound so no recording is swallowed.
			unkeyedMode = models.HasRequestKeys(opts.Kind)
			var err error
			whole, err = RangeRecordedSet(db, opts.Kind, visit)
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
				if firstUnused == nil && (!repeat || lastUsed == nil) {
					return nil, nil
				}
			}
		}

		winner := firstUnused
		if winner == nil && repeat {
			winner = lastUsed
		}
		if winner == nil {
			if whole && !unkeyedCapped && !foundAnyEqual && !skippedByPolicy && len(refused) == 0 && canMemo && cache != nil {
				// Re-verify generation before memoizing so a concurrent restage
				// never poisons the new generation's miss cache.
				if curGen, ok := appStartDiskSetGen(db); ok && curGen == setGen && KeptGeneration(curGen.gen) {
					cache.recordMiss(missKey)
					cache.arm(root)
				}
			}
			return nil, nil
		}

		if db.MarkMockAsUsed(*winner) {
			if opts.Logger != nil {
				opts.Logger.Debug("answered from disk at the start: "+winner.Name,
					zap.String("kind", string(opts.Kind)),
					zap.String("mock", winner.Name))
			}
			return winner, nil
		}
		// At app start, MockManager.bootStagedVisible requires OutsideTestPool
		// to have registered the kind (and any held startup mocks) on the
		// active view. If a caller reached FindExactAppStartDiskMock without
		// calling OutsideTestPool first, prime it once and retry the door.
		if !bootOfferedArmed {
			bootOfferedArmed = true
			if _, _, ok := OutsideTestPool(db, opts.Kind); ok && db.MarkMockAsUsed(*winner) {
				if opts.Logger != nil {
					opts.Logger.Debug("answered from disk at the start: "+winner.Name,
						zap.String("kind", string(opts.Kind)),
						zap.String("mock", winner.Name))
				}
				return winner, nil
			}
		}
		if !ConsumeRefused(db, winner.Name) {
			return winner, nil
		}
		if winner.Name == "" {
			return nil, nil
		}
		if refused == nil {
			refused = make(map[string]struct{}, 4)
		}
		refused[winner.Name] = struct{}{}
	}
	return nil, nil
}
