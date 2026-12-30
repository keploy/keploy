package http

import (
	"context"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

const (
	maxGiantExactStores  = 16
	maxGiantExactBuckets = 64
	giantExactLoadChunk  = 64
	giantExactMaxRetries = 8
)

type giantExactRestageSlot struct {
	c   *giantExactCache
	key any
}

type giantExactEpoch struct {
	hasSetGen     bool
	setGen        uint64
	hasOutRev     bool
	outRev        uint64
	hasPause      bool
	curPause      int
	hasSeq        bool
	seqTest       string
	seqWorkerBand bool
	cutoffNano    int64
	windowRewinds uint64
}

type giantExactBucketKey struct {
	exactWinKey string
	method      string
	path        string
	sameHost    bool
	hostKey     string
}

type giantExactBucket struct {
	// loadMu serializes on-demand off-heap chunk decoding so 200 concurrent
	// callers decode at most one copy per recording (never 1 per caller).
	// Store chunk reads run under loadMu; h.claim and WhenRestaged never do.
	loadMu sync.Mutex

	mu              sync.Mutex
	loaded          []*models.Mock
	loadedNames     map[string]struct{}
	servedNames     map[string]struct{}
	inFlight        map[int]struct{}
	cursor          int
	exhausted       bool
	anyComplex      bool
	hasConsume      bool
	consumeMode     models.ConsumeMode
	lastKept        *models.Mock
	lastLoaded      *models.Mock
	refHeadersBuilt bool
	refHeaders      map[string]string
	refHeaderList   []rankingHeaderEntry
	uniformHeaders  bool
}

type giantExactStoreState struct {
	mu      sync.Mutex
	epoch   giantExactEpoch
	buckets map[giantExactBucketKey]*giantExactBucket
}

type giantExactCache struct {
	mu   sync.Mutex
	byDB map[any]*giantExactStoreState
}

func (c *giantExactCache) release(key any) {
	c.mu.Lock()
	delete(c.byDB, key)
	c.mu.Unlock()
}

func (c *giantExactCache) entryCount() int {
	c.mu.Lock()
	n := len(c.byDB)
	c.mu.Unlock()
	return n
}

// GiantExactCacheLen reports the number of stores currently cached in h's
// giant off-heap exact-pick cache (read-only test helper for per-set drop proofs).
func (h *HTTP) GiantExactCacheLen() int { return h.giantExact.entryCount() }

func (c *giantExactCache) bucketFor(base, db integrations.MockMemDb, epoch giantExactEpoch, bkey giantExactBucketKey) *giantExactBucket {
	key := any(base)
	if key == nil {
		key = any(db)
	}
	if key == nil {
		return nil
	}

	c.mu.Lock()
	st := c.byDB[key]
	c.mu.Unlock()

	if st == nil {
		// Arm WhenRestaged strictly outside c.mu BEFORE inserting into c.byDB so
		// a concurrent restage or Close cannot slip past our write without
		// dropping this entry (zero store hooks under locks).
		hookTarget := base
		if hookTarget == nil {
			hookTarget = db
		}
		var evicted atomic.Bool
		integrations.WhenRestaged(hookTarget, giantExactRestageSlot{c: c, key: key}, func() {
			evicted.Store(true)
			c.release(key)
		})
		if evicted.Load() {
			return nil
		}
		c.mu.Lock()
		st = c.byDB[key]
		if st == nil && !evicted.Load() {
			if c.byDB == nil || len(c.byDB) >= maxGiantExactStores {
				c.byDB = make(map[any]*giantExactStoreState, 4)
			}
			st = &giantExactStoreState{
				epoch:   epoch,
				buckets: make(map[giantExactBucketKey]*giantExactBucket, 4),
			}
			c.byDB[key] = st
		}
		c.mu.Unlock()
		if st == nil {
			return nil
		}
	}

	st.mu.Lock()
	if st.epoch != epoch {
		st.epoch = epoch
		st.buckets = make(map[giantExactBucketKey]*giantExactBucket, 4)
	}
	b := st.buckets[bkey]
	if b == nil {
		if len(st.buckets) >= maxGiantExactBuckets {
			st.buckets = make(map[giantExactBucketKey]*giantExactBucket, 4)
		}
		b = &giantExactBucket{
			loadedNames:    make(map[string]struct{}, giantExactLoadChunk),
			servedNames:    make(map[string]struct{}, giantExactLoadChunk),
			inFlight:       make(map[int]struct{}, 16),
			uniformHeaders: true,
		}
		st.buckets[bkey] = b
	}
	st.mu.Unlock()
	return b
}

func (b *giantExactBucket) hasLoadedName(name string) bool {
	if b == nil || name == "" {
		return false
	}
	b.mu.Lock()
	_, ok := b.loadedNames[name]
	b.mu.Unlock()
	return ok
}

type giantWindowRewindReader interface {
	WindowRewinds() (uint64, time.Time)
}

func giantExactEpochFor(base, db integrations.MockMemDb) (giantExactEpoch, bool) {
	if db == nil {
		return giantExactEpoch{}, false
	}
	if integrations.CallViewMoved(db) {
		return giantExactEpoch{}, false
	}
	target := base
	if target == nil {
		target = db
	}
	var ep giantExactEpoch
	ep.setGen, ep.hasSetGen = integrations.RecordedSetGenOf(target)
	ep.outRev, ep.hasOutRev = integrations.OutsidePoolStructuralRevision(db, models.HTTP)
	if ep.hasOutRev && (ep.outRev == 0 || !integrations.KeptGeneration(ep.outRev)) {
		return giantExactEpoch{}, false
	}
	if !ep.hasSetGen && !ep.hasOutRev {
		return giantExactEpoch{}, false
	}
	if curPause, _, hasSched := integrations.CurrentPauseIndex(db); hasSched {
		ep.hasPause = true
		ep.curPause = curPause
	}
	if sv, hasSV := integrations.SequenceViewOf(db); hasSV {
		ep.hasSeq = true
		ep.seqTest = sv.Test
		ep.seqWorkerBand = sv.WorkerBand
	}
	if cutoff := integrations.StartupCutoffOf(db); !cutoff.IsZero() {
		ep.cutoffNano = cutoff.UnixNano()
	}
	if wr, ok := target.(giantWindowRewindReader); ok {
		ep.windowRewinds, _ = wr.WindowRewinds()
	} else if wr, ok := db.(giantWindowRewindReader); ok {
		ep.windowRewinds, _ = wr.WindowRewinds()
	}
	return ep, true
}

var giantExactOutsideFastServedCount atomic.Int64

// GiantExactOutsideFastServedCountForTest returns the monotonic count of calls
// served by tryGiantExactOutsideFastWithBucket (for parity test coverage proofs).
func GiantExactOutsideFastServedCountForTest() int64 {
	return giantExactOutsideFastServedCount.Load()
}

// tryGiantExactOutsideFast serves an outside-of-test exact match from a
// deferred giant off-heap HTTP cohort (>4,096 recordings) in O(1) amortized
// work with at most ONE decoded copy per recording (never one per caller) and
// zero concurrent lost-claim stampede across 200 callers.
//
// It never guesses or relaxes any comparison: on any complex recording
// (noise, clocks, variables, readable-person/multi-login headers, redacted
// URLs, multi-boot-epoch, non-read ConsumeCursorSaturate, out-of-order
// recordedBefore, or non-matching body/query/header), it returns matched=false
// so the caller runs the full streamExactBody / streamLax path unchanged.
// Single/uniform opaque or fresh-unknown login cohorts are served with full
// M1 login-wall parity.
func (h *HTTP) tryGiantExactOutsideFast(
	ctx context.Context,
	how *servedAs,
	input *req,
	mockDb integrations.MockMemDb,
	perTestMocks []*models.Mock,
	exactWinKey string,
	sameHostOnly bool,
	liveDest destination,
	sawOtherHost *bool,
	own func(*models.Mock) bool,
	headerNoise map[string][]string,
	strictPtr *strictNoise,
	statefulMocks bool,
	filterChunk func(raw []*models.Mock, sameHostOnly bool, sawOtherHost *bool) []*models.Mock,
) (matched bool, served *models.Mock, retry bool, err error) {
	return h.tryGiantExactOutsideFastWithBucket(
		ctx, how, input, mockDb, perTestMocks, exactWinKey, sameHostOnly, liveDest, sawOtherHost, own, headerNoise, strictPtr, statefulMocks, filterChunk, nil, false,
	)
}

func (h *HTTP) tryGiantExactOutsideFastWithBucket(
	ctx context.Context,
	how *servedAs,
	input *req,
	mockDb integrations.MockMemDb,
	perTestMocks []*models.Mock,
	exactWinKey string,
	sameHostOnly bool,
	liveDest destination,
	sawOtherHost *bool,
	own func(*models.Mock) bool,
	headerNoise map[string][]string,
	strictPtr *strictNoise,
	statefulMocks bool,
	filterChunk func(raw []*models.Mock, sameHostOnly bool, sawOtherHost *bool) []*models.Mock,
	residentBucket []*models.Mock,
	useResidentBucket bool,
) (matched bool, served *models.Mock, retry bool, err error) {
	if input == nil || input.url == nil || exactWinKey == "" || mockDb == nil {
		return false, nil, false, nil
	}
	if len(input.body) > 0 {
		// Body-carrying calls stay on tryBodyWinKeyFast / streamExactBody so
		// we never pay a speculative chunk decode before bailing on body reads.
		return false, nil, false, nil
	}
	if httpCompareBypassFastPaths.Load() || h.verifying() || isDryMatch(ctx) {
		return false, nil, false, nil
	}
	sv, hasSV := integrations.SequenceViewOf(mockDb)
	bgCursor, hasBG := integrations.BackgroundCursorOf(mockDb)
	openTestWorker := false
	if hasSV && sv.WorkerBand {
		return false, nil, false, nil
	}
	if hasSV && sv.Test != "" {
		// Inside an open test, ExactPoolWindow's visibleInOpenTest yields only
		// v.worker (and v.bg when S12 background is active) whenever v.declared
		// is empty (sv.Declared == nil). Fail closed if declared session mocks
		// exist or neither background nor worker-pool cursors are active.
		if sv.Declared != nil || (!hasBG && (sv.Worker == nil || sv.Between == nil)) {
			return false, nil, false, nil
		}
		openTestWorker = true
	} else if hasSV && sv.Worker != nil {
		return false, nil, false, nil
	}
	if len(perTestMocks) > 0 {
		// When an open test holds per-test mocks, only use the giant outside
		// bucket if provably no owned/non-worker mock in perTestMocks can match
		// (method, path) and URL redaction cannot alias another path onto livePath.
		// Non-owned worker/background mocks already admitted into resident memory
		// belong to the same outside cohort handled by this bucket.
		if !openTestWorker || httpSetMayHaveRedactedURL(mockDb) || hasAnyHTTPMockMatchingOrOpaqueMethodPath(perTestMocks, own, sv.Worker, hasBG, input.method, input.url.Path) {
			return false, nil, false, nil
		}
	}
	liveH := buildLiveHeaderLower(input.header)
	if models.RequestPersonIdentity(liveH, string(input.body)) != "" {
		return false, nil, false, nil
	}
	liveHasLogin := liveHasOutsideLoginHeader(input.header)
	coarseWinKey := httpCoarseKeyFromWindowKey(exactWinKey)
	if meta, hasMeta := httpGlobalPoolMetaOf(mockDb); hasMeta && meta != nil && !httpCohortConsumeModeHomogeneous(mockDb, []string{exactWinKey}) {
		return false, nil, false, nil
	}
	startupCutoff := integrations.StartupCutoffOf(mockDb)
	maxBootEpoch, maxBootKnown := integrations.MaxStartupBootEpochOf(mockDb, startupCutoff, models.HTTP, exactWinKey)
	if !maxBootKnown || maxBootEpoch > 0 {
		return false, nil, false, nil
	}

	base, _ := ctx.Value(storeBaseKey{}).(integrations.MockMemDb)
	epoch, okEp := giantExactEpochFor(base, mockDb)
	if !okEp {
		return false, nil, false, nil
	}

	method := input.method
	path := input.url.Path
	reqQuery := input.url.Query()
	isReadOnly := isReadOnlyOrLookupHTTPInput(input)
	if isReadOnly && !integrations.MockReplaySession(mockDb) && !isHTTPBeforeFirstTest(mockDb) {
		if curP, schedP, hasP := integrations.CurrentPauseIndex(mockDb); hasP && schedP != nil && curP >= 2 {
			return false, nil, false, nil
		}
	}

	hostKey := ""
	if sameHostOnly {
		hostKey = liveDest.key
		if hostKey == "" {
			hostKey = liveDest.host
		}
	}
	bkey := giantExactBucketKey{
		exactWinKey: exactWinKey,
		method:      method,
		path:        path,
		sameHost:    sameHostOnly,
		hostKey:     hostKey,
	}
	b := h.giantExact.bucketFor(base, mockDb, epoch, bkey)
	if b == nil {
		return false, nil, false, nil
	}

	sg, hasSG := mockDb.(integrations.StagingGenerations)
	sr, hasSR := mockDb.(integrations.SpentReader)
	baseSpent := outsideUsedOf(mockDb)
	servedTracker := servedInReplayFor(mockDb)
	tr := h.oneLoginCITrackerFor(mockDb)
	cs, hasCS := mockDb.(integrations.MockCursor)

	isDeleteSpent := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		if hasSR && sr.Spent(m) {
			return true
		}
		if hasSG && m.Name != "" && sg.MockSpent(m.Name) {
			return true
		}
		return false
	}
	cursorForMock := func(m *models.Mock) integrations.MockCursor {
		if !statefulMocks || m == nil || m.TestModeInfo.Consume != models.ConsumeCursorSaturate || !hasSV {
			return nil
		}
		if hasBG && bgCursor != nil && own != nil && !own(m) {
			return bgCursor
		}
		if openTestWorker && sv.Worker != nil && sv.Between != nil && sv.Worker(m) {
			return sv.Between
		}
		return sv.Cursor
	}
	servedKey := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		return "served\x00" + m.Name
	}
	isAlreadyUsed := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		if isDeleteSpent(m) {
			return true
		}
		if baseSpent != nil && m.Name != "" && baseSpent(m.Name) {
			return true
		}
		if servedTracker != nil && m.Name != "" && servedTracker.wasServedInReplay(m.Name) {
			return true
		}
		if mc := cursorForMock(m); mc != nil {
			if mc.MockCursorIndex(servedKey(m), 2) > 0 {
				return true
			}
		}
		return false
	}

	// checkEligible verifies that a newly loaded recording satisfies every
	// safety precondition for O(1) giant exact pick.
	checkEligible := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil || m.Name == "" {
			return false
		}
		if hasSV && sv.Declared != nil && sv.Declared(m) {
			return false
		}
		if openTestWorker {
			if m.IsProtocolPhase() || (own != nil && own(m)) {
				return false
			}
			if !hasBG && (sv.Worker == nil || !sv.Worker(m)) {
				return false
			}
		}
		if isOpenAtStop(m) || isExpectContinueRefused(m) {
			return false
		}
		if httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Clocks) > 0 ||
			hasVariables(m) || h.cachedMockPerson(m) != "" || mockHasRedactedURLSlot(m) ||
			pathHasRedactedSegment(m) || mockMayHaveMaskedURL(m) ||
			integrations.AbsentVerdictFor(mockDb, m) != nil ||
			(strictPtr != nil && strictPtr.absent != nil && strictPtr.absent.AbsentOK(m) != nil) ||
			integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) {
			return false
		}
		if ep := m.Spec.Metadata[models.BootEpochMetadataKey]; ep != "" && ep != "0" {
			return false
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			if !isReadOnly {
				return false
			}
			if !hasSV && integrations.ExactServing(mockDb) {
				return false
			}
		}
		return true
	}

	checkExactFit := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil {
			return false
		}
		if strictPtr != nil {
			return strictFitsMock(ctx, input, liveDest, m, *strictPtr)
		}
		if string(m.Spec.HTTPReq.Method) != method {
			return false
		}
		if mm, mp, okP := fastIndexedRequest(m); !okP || mm != method || mp != path {
			return false
		}
		if sameHostOnly && !sameDestination(liveDest, recordedDestination(m)) {
			return false
		}
		if !sameHostOnly && liveDest.host != "" && !sameDestination(liveDest, recordedDestination(m)) {
			return false
		}
		recBody := m.Spec.HTTPReq.EffectiveBody()
		if len(recBody) != len(input.body) || recBody != string(input.body) {
			return false
		}
		if !h.queryParamsMatchWithNoiseOpts(ctx, m.Spec.HTTPReq.URLParams, reqQuery, nil, nil, nil, false, false, dynamicval.Options{}, nil) {
			return false
		}
		if okH, _ := h.headersContainKeysWithAbsentCtx(ctx, m.Spec.HTTPReq.Header, input.header, headerNoise, m.Spec.Metadata, nil, nil, models.RequestHeaderAbsentNoise{}, liveDest.host); !okH {
			return false
		}
		// Require request-meaning headers (Accept, Content-Type, X-Tenant-Id,
		// etc.) to match live values so differing values fall back to full
		// ranking.
		for k, rv := range m.Spec.HTTPReq.Header {
			lk := strings.ToLower(k)
			if !models.IsRequestMeaningHeader(lk) {
				continue
			}
			if lv, okL := liveH[lk]; !okL || lv != rv {
				return false
			}
		}
		return true
	}

	loadOneChunk := func() (int, error) {
		b.loadMu.Lock()
		defer b.loadMu.Unlock()

		// Re-check under b.mu: another goroutine may have just loaded a chunk
		// while we waited on loadMu.
		b.mu.Lock()
		if b.exhausted || b.anyComplex {
			b.mu.Unlock()
			return 0, nil
		}
		hasUnclaimed := false
		for i := b.cursor; i < len(b.loaded); i++ {
			m := b.loaded[i]
			if m == nil {
				continue
			}
			if _, busy := b.inFlight[i]; busy {
				continue
			}
			if _, already := b.servedNames[m.Name]; already {
				continue
			}
			hasUnclaimed = true
			break
		}
		b.mu.Unlock()
		if hasUnclaimed {
			return 1, nil
		}

		var activeOpenCursor integrations.MockCursor
		if statefulMocks && openTestWorker {
			if hasBG && bgCursor != nil {
				activeOpenCursor = bgCursor
			} else if sv.Between != nil {
				activeOpenCursor = sv.Between
			}
		}
		deferLoadName := func(name string) bool {
			if b.hasLoadedName(name) {
				return true
			}
			if name != "" {
				if hasSG && sg.MockSpent(name) {
					return true
				}
				if activeOpenCursor != nil && activeOpenCursor.MockCursorIndex("served\x00"+name, 2) > 0 {
					return true
				}
			}
			return false
		}

		// Load ONE fresh chunk of up to giantExactLoadChunk unseen unused mocks
		// from disk. Already-loaded or already-served names are skipped by
		// metadata before gob decoding so repeated calls across open tests
		// never re-decode prior chunks.
		fresh := make([]*models.Mock, 0, giantExactLoadChunk)
		seenInBatch := make(map[string]struct{}, giantExactLoadChunk)
		stoppedEarly := false
		var localOtherHost atomic.Bool
		sErr := mergeHTTPGiantChunksWithDeferResident(mockDb, nil, residentBucket, useResidentBucket, []string{exactWinKey}, giantExactLoadChunk, deferLoadName, func(raw []*models.Mock) bool {
			var otherFlag bool
			ch := filterChunk(raw, sameHostOnly, &otherFlag)
			if otherFlag {
				localOtherHost.Store(true)
			}
			for _, m := range ch {
				if m == nil || m.Name == "" {
					continue
				}
				if mm, mp, okP := fastIndexedRequest(m); !okP || mm != method || mp != path {
					continue
				}
				if b.hasLoadedName(m.Name) {
					continue
				}
				if _, dup := seenInBatch[m.Name]; dup {
					continue
				}
				if isAlreadyUsed(m) {
					continue
				}
				seenInBatch[m.Name] = struct{}{}
				fresh = append(fresh, m)
				if len(fresh) >= giantExactLoadChunk {
					stoppedEarly = true
					return false
				}
			}
			return true
		})
		if localOtherHost.Load() && sawOtherHost != nil {
			*sawOtherHost = true
		}
		if sErr != nil {
			return 0, sErr
		}

		// Validate eligibility and uniform ranking headers strictly outside b.mu.
		complexFound := false
		for _, m := range fresh {
			if !checkEligible(m) {
				complexFound = true
				break
			}
		}

		added := 0
		b.mu.Lock()
		if complexFound {
			b.anyComplex = true
			b.mu.Unlock()
			return 0, nil
		}
		for _, m := range fresh {
			if !b.hasConsume {
				b.hasConsume = true
				b.consumeMode = m.TestModeInfo.Consume
			} else if b.consumeMode != m.TestModeInfo.Consume {
				b.anyComplex = true
				b.mu.Unlock()
				return 0, nil
			}
			if b.lastLoaded != nil && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && recordedBefore(m, b.lastLoaded) {
				b.anyComplex = true
				b.mu.Unlock()
				return 0, nil
			}
			if !b.refHeadersBuilt {
				h0 := m.Spec.HTTPReq.Header
				b.refHeaders = make(map[string]string, len(h0))
				b.refHeaderList = make([]rankingHeaderEntry, 0, len(h0))
				for k, v := range h0 {
					lk, ok := isOutsideUniformHeaderKey(k)
					if !ok {
						continue
					}
					if prev, dup := b.refHeaders[lk]; dup {
						if prev != v {
							b.uniformHeaders = false
							break
						}
						continue
					}
					b.refHeaders[lk] = v
					b.refHeaderList = append(b.refHeaderList, rankingHeaderEntry{origKey: k, lower: lk, val: v})
				}
				b.refHeadersBuilt = true
			} else if b.uniformHeaders && !sameOutsideUniformHeaders(b.refHeaders, b.refHeaderList, m.Spec.HTTPReq.Header) {
				b.uniformHeaders = false
			}
			if _, exists := b.loadedNames[m.Name]; !exists {
				b.loadedNames[m.Name] = struct{}{}
				b.loaded = append(b.loaded, m)
				b.lastLoaded = m
				added++
			}
		}
		if !stoppedEarly {
			b.exhausted = true
		}
		b.mu.Unlock()
		return added, nil
	}

	const maxChunkLoadSteps = 256
	loadSteps := 0
	for attempt := 0; attempt < giantExactMaxRetries; attempt++ {
		if ctx.Err() != nil {
			return false, nil, false, ctx.Err()
		}

		var (
			picked          *models.Mock
			pickedIdx       = -1
			fromUnusedPhase = false
			needLoad        = false
			bailToFull      = false
		)

		b.mu.Lock()
		if b.anyComplex {
			b.mu.Unlock()
			return false, nil, false, nil
		}
		for i := b.cursor; i < len(b.loaded); i++ {
			m := b.loaded[i]
			if m == nil {
				if i == b.cursor {
					b.cursor = i + 1
				}
				continue
			}
			if _, busy := b.inFlight[i]; busy {
				// Never advance b.cursor past an in-flight entry so a lost/cancelled
				// claim remains visible to subsequent callers.
				continue
			}
			if _, already := b.servedNames[m.Name]; already {
				if m.TestModeInfo.Consume == models.ConsumeCursorSaturate || m.TestModeInfo.Consume == models.ConsumeReuse {
					if b.lastKept == nil || !recordedBefore(m, b.lastKept) {
						b.lastKept = m
					}
				}
				if i == b.cursor {
					b.cursor = i + 1
				}
				continue
			}
			// Reserve slot i optimistically before dropping b.mu so no two
			// concurrent callers ever pick the same recording.
			b.inFlight[i] = struct{}{}
			picked = m
			pickedIdx = i
			fromUnusedPhase = true
			break
		}
		if picked == nil && !b.exhausted {
			needLoad = true
		}
		uniformNow := b.uniformHeaders
		lastKeptCand := b.lastKept
		exhaustedNow := b.exhausted
		b.mu.Unlock()

		if needLoad {
			added, lErr := loadOneChunk()
			if lErr != nil {
				return false, nil, false, lErr
			}
			// Retry loop immediately only when loading actually made unclaimed
			// recordings available (strictly bounded by maxChunkLoadSteps so an
			// all-spent or all-in-flight cohort can never spin indefinitely).
			b.mu.Lock()
			stillComplex := b.anyComplex
			noMore := b.exhausted && b.cursor >= len(b.loaded)
			b.mu.Unlock()
			if stillComplex {
				return false, nil, false, nil
			}
			if added > 0 && !noMore && loadSteps < maxChunkLoadSteps {
				loadSteps++
				attempt--
				continue
			}
			// Exhausted with nothing in unused phase: fall into phase-2 check below.
			b.mu.Lock()
			uniformNow = b.uniformHeaders
			lastKeptCand = b.lastKept
			exhaustedNow = b.exhausted
			b.mu.Unlock()
		}

		// Phase 1: verify candidate outside b.mu (store checks + fit check).
		var (
			rollbackLogin   func()
			emitLoginNotice func(*models.Mock)
		)
		if picked != nil {
			// If another code path already spent/served picked, drop it and loop in place.
			if isAlreadyUsed(picked) {
				delSpent := isDeleteSpent(picked)
				b.mu.Lock()
				delete(b.inFlight, pickedIdx)
				b.servedNames[picked.Name] = struct{}{}
				if !delSpent && (b.lastKept == nil || !recordedBefore(picked, b.lastKept)) {
					b.lastKept = picked
				}
				b.loaded[pickedIdx] = nil
				if pickedIdx == b.cursor {
					b.cursor = pickedIdx + 1
				}
				b.mu.Unlock()
				continue
			}
			// Require uniform ranking headers (or exact fit) so differing ranking
			// headers fall back to full ranking.
			if !uniformNow || !checkExactFit(picked) {
				b.mu.Lock()
				delete(b.inFlight, pickedIdx)
				b.mu.Unlock()
				bailToFull = true
			}
		} else if exhaustedNow && isReadOnly && lastKeptCand != nil && uniformNow && !isDeleteSpent(lastKeptCand) {
			// Phase 2 (all unused exhausted): repeat newest-served keeping-door
			// recording for repeatable reads.
			if checkExactFit(lastKeptCand) {
				picked = lastKeptCand
				fromUnusedPhase = false
			} else {
				bailToFull = true
			}
		} else {
			// Exhausted with zero matching recordings (miss): let full path /
			// RunStartHerdMiss handle diagnosis and miss caching.
			return false, nil, false, nil
		}

		if !bailToFull && (liveHasLogin || mockHasOutsideLoginHeader(picked)) {
			exactLogin := sameOutsideLoginAndCredHeaders(liveH, picked)
			loginOK := exactLogin
			if !loginOK && !hasNonWallCredHeader(liveH, picked.Spec.HTTPReq.Header) {
				inCohort, auth := httpCohortContainsLiveLogin(mockDb, coarseWinKey, liveH)
				if auth && !inCohort {
					if strictPtr == nil || httpCohortSingleOrNoLogin(mockDb, coarseWinKey) {
						loginOK = true
					}
				}
			}
			if !loginOK {
				if fromUnusedPhase && pickedIdx >= 0 {
					b.mu.Lock()
					delete(b.inFlight, pickedIdx)
					b.mu.Unlock()
				}
				bailToFull = true
			} else if strictPtr != nil {
				kept, _, _ := h.filterLoginWallFits(ctx, input, liveDest, []*models.Mock{picked}, own, mockDb, *strictPtr)
				if len(kept) == 0 {
					if fromUnusedPhase && pickedIdx >= 0 {
						b.mu.Lock()
						delete(b.inFlight, pickedIdx)
						b.mu.Unlock()
					}
					bailToFull = true
				} else {
					var ranked []*models.Mock
					ranked, rollbackLogin, emitLoginNotice = h.rankLoginHeaderFits(input, liveDest, kept, mockDb, *strictPtr)
					if len(ranked) == 0 {
						if rollbackLogin != nil {
							rollbackLogin()
							rollbackLogin = nil
						}
						if fromUnusedPhase && pickedIdx >= 0 {
							b.mu.Lock()
							delete(b.inFlight, pickedIdx)
							b.mu.Unlock()
						}
						bailToFull = true
					}
				}
			}
		}

		if bailToFull {
			return false, nil, false, nil
		}

		claimCtx := ctx
		if !openTestWorker || strictPtr == nil || (!provenswitch.On() && !integrations.ExactServing(mockDb) && isReadOnly && !mockHasDifferingLoginHeader(input, picked, *strictPtr)) {
			claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
		}
		svMock, claimed, cErr := h.claim(claimCtx, picked, mockDb, nil, nil)
		if cErr != nil {
			if rollbackLogin != nil {
				rollbackLogin()
			}
			if fromUnusedPhase && pickedIdx >= 0 {
				b.mu.Lock()
				delete(b.inFlight, pickedIdx)
				b.mu.Unlock()
			}
			return false, nil, false, cErr
		}
		if !claimed {
			if rollbackLogin != nil {
				rollbackLogin()
			}
			if fromUnusedPhase && pickedIdx >= 0 {
				usedNow := isAlreadyUsed(picked)
				b.mu.Lock()
				delete(b.inFlight, pickedIdx)
				if usedNow {
					b.servedNames[picked.Name] = struct{}{}
					b.loaded[pickedIdx] = nil
					if pickedIdx == b.cursor {
						b.cursor = pickedIdx + 1
					}
				}
				b.mu.Unlock()
				if !usedNow {
					return false, nil, false, nil
				}
				continue
			}
			// Phase-2 repeat failed to claim: clear stale lastKept and fall back
			// to the full path cleanly so no repeat-last loop can ever spin.
			b.mu.Lock()
			if b.lastKept == picked {
				b.lastKept = nil
			}
			b.mu.Unlock()
			return false, nil, false, nil
		}

		// Claim succeeded! Sync all store cursors and trackers outside locks.
		giantExactOutsideFastServedCount.Add(1)
		if svMock != nil {
			if emitLoginNotice != nil {
				emitLoginNotice(svMock)
			}
			recordServedAbsentExcusedForHTTP(ctx, mockDb, picked, input, headerNoise, false)
			if isReadOnly && servedTracker != nil && picked.Name != "" {
				servedTracker.recordServedWithDateSig(picked.Name, liveReadDateSignature(input))
				servedTracker.recordServedOwnExact(picked.Name)
			}
			if mc := cursorForMock(picked); mc != nil {
				key := servedKey(picked)
				if mc.MockCursorIndex(key, 2) == 0 {
					mc.AdvanceMockCursor(key, 0, 2)
				}
			} else if !hasSV && hasCS && statefulMocks && picked.TestModeInfo.Consume == models.ConsumeCursorSaturate && picked.Spec.HTTPReq != nil {
				seqKey, okKey := models.StatefulSequenceKey(picked)
				if !okKey {
					seqKey = cursorKey(string(picked.Spec.HTTPReq.Method), picked.Spec.HTTPReq.URL, picked.Spec.HTTPReq.EffectiveBody())
				}
				if picked.TestModeInfo.Lifetime == models.LifetimePerTest && own != nil && !own(picked) {
					seqKey = outsideWindowCursorPrefix + seqKey
				}
				curVal := cs.MockCursorIndex(seqKey, math.MaxInt)
				if curVal >= 0 {
					cs.AdvanceMockCursor(seqKey, curVal, math.MaxInt)
				}
			}
			if isReadOnly && tr != nil && picked.Name != "" {
				tr.markRuleAServed(picked.Name)
			}
			if openTestWorker && strictPtr != nil && isReadOnly && input.url != nil && (input.url.RawQuery != "" || len(input.body) > 0) {
				if bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb); bindingStore != nil && testStamp != 0 {
					bindingStore.recordLiveServedRead(testStamp, input, liveDest, picked, svMock, nil, true, integrations.AppClockNow(mockDb, time.Now().UTC()))
				}
			}
			noteServedAs(how, false, false)
		}

		if fromUnusedPhase && pickedIdx >= 0 {
			delSpent := isDeleteSpent(picked)
			b.mu.Lock()
			delete(b.inFlight, pickedIdx)
			b.servedNames[picked.Name] = struct{}{}
			if !delSpent && (b.lastKept == nil || !recordedBefore(picked, b.lastKept)) {
				b.lastKept = picked
			}
			// Release slot pointer immediately so every served recording (except
			// the single newest keeping-door lastKept) is GC-eligible right away.
			b.loaded[pickedIdx] = nil
			if pickedIdx == b.cursor {
				b.cursor = pickedIdx + 1
			}
			b.mu.Unlock()
		}
		return true, svMock, false, nil
	}

	return false, nil, false, nil
}

// hasAnyHTTPMockMatchingOrOpaqueMethodPath reports whether any owned or
// non-worker mock in mocks shares (method, normalized path) with livePath, has
// an unparseable URL, or carries variables/redacted/masked URL slots that could
// alias onto livePath. Already-admitted non-owned worker/background mocks
// belong to the same outside cohort served by tryGiantExactOutsideFastWithBucket.
func hasAnyHTTPMockMatchingOrOpaqueMethodPath(mocks []*models.Mock, own func(*models.Mock) bool, isWorker func(*models.Mock) bool, hasBG bool, method, livePath string) bool {
	if len(mocks) == 0 {
		return false
	}
	normLive := normalizeExactPath(livePath)
	for _, m := range mocks {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			continue
		}
		if own != nil && !own(m) && !m.IsProtocolPhase() && (hasBG || (isWorker != nil && isWorker(m))) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != method {
			continue
		}
		if hasVariables(m) || mockHasRedactedURLSlot(m) || pathHasRedactedSegment(m) || mockMayHaveMaskedURL(m) {
			return true
		}
		mp, ok := recordedURLPath(m.Spec.HTTPReq.URL)
		if !ok || normalizeExactPath(mp) == normLive {
			return true
		}
	}
	return false
}

// sameOutsideLoginAndCredHeaders reports whether every login-wall and
// outside-credential header matches verbatim between liveH and m's recorded
// headers in both directions, skipping value mismatches on headers whose
// recorded value was redacted or masked on m.
func sameOutsideLoginAndCredHeaders(liveH map[string]string, m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recHdr := m.Spec.HTTPReq.Header
	recLower := make(map[string]string, 2)
	for hk, rv := range recHdr {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) && !isOutsideWriteCredentialHeader(lk) {
			continue
		}
		recLower[lk] = rv
		lv, ok := liveH[lk]
		if !ok {
			return false
		}
		if lv != rv && !httpLoginHeaderRedactedForMock(m, lk, rv) {
			return false
		}
	}
	for lk, lv := range liveH {
		if !models.IsLoginWallHeader(lk) && !isOutsideWriteCredentialHeader(lk) {
			continue
		}
		rv, ok := recLower[lk]
		if !ok {
			return false
		}
		if rv != lv && !httpLoginHeaderRedactedForMock(m, lk, rv) {
			return false
		}
	}
	return true
}

// hasNonWallCredHeader reports whether liveH or recHdr carries a credential
// header outside models.IsLoginWallHeader (which cohort loginHashes does not track).
func hasNonWallCredHeader(liveH map[string]string, recHdr map[string]string) bool {
	for lk := range liveH {
		if isOutsideWriteCredentialHeader(lk) && !models.IsLoginWallHeader(lk) {
			return true
		}
	}
	for hk := range recHdr {
		lk := strings.ToLower(hk)
		if isOutsideWriteCredentialHeader(lk) && !models.IsLoginWallHeader(lk) {
			return true
		}
	}
	return false
}
