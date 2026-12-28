package generic

import (
	"context"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	genericShapeBucketMinPool           = 16
	genericShapeBucketBigShapeThreshold = 256
)

func genericShapeBucketRAMTooSmall(db integrations.MockMemDb, residentCount int) bool {
	if residentCount >= genericShapeBucketMinPool {
		return false
	}
	rootDb := unwrapGenericBaseDB(db)
	if rootDb == nil {
		rootDb = db
	}
	return !integrations.WindowKindActive(db, models.GENERIC) && !integrations.WindowKindActive(rootDb, models.GENERIC)
}

var shapeBucketBypassForTest atomic.Bool

func shapeBucketFastPathBypassed() bool {
	return outsideRuleABypassFastPathForTest.Load() || shapeBucketBypassForTest.Load()
}

var (
	genericShapeBucketQueryCalls  atomic.Int64
	genericShapeBucketQueryLogged atomic.Bool
)

type genericShapeBucketLoggerCtxKey struct{}

func withGenericShapeBucketLogger(ctx context.Context, logger *zap.Logger) context.Context {
	if ctx == nil || logger == nil {
		return ctx
	}
	return context.WithValue(ctx, genericShapeBucketLoggerCtxKey{}, logger)
}

func genericShapeBucketLoggerOf(ctx context.Context) *zap.Logger {
	if ctx == nil {
		return nil
	}
	l, _ := ctx.Value(genericShapeBucketLoggerCtxKey{}).(*zap.Logger)
	return l
}

func noteGenericShapeBucketQuery(ctx context.Context, site string, live GenericShapeBucketLive, res integrations.ShapeBucketQueryResult) {
	n := genericShapeBucketQueryCalls.Add(1)
	if !genericShapeBucketQueryLogged.Swap(true) || n == 200 {
		logger := genericShapeBucketLoggerOf(ctx)
		if logger == nil {
			logger = zap.L()
		}
		if logger != nil {
			logger.Info("shape_bucket_index_query_active",
				zap.String("protocol", "generic_mssql"),
				zap.String("site", site),
				zap.Bool("is_tds", live.IsTDS),
				zap.Bool("is_write", live.IsWrite),
				zap.Int64("query_calls", n),
				zap.Bool("never_recorded", res.NeverRecorded),
				zap.Bool("giant_bucket", res.GiantBucket),
			)
		}
	}
}

type genericShapeBucketStoreClaimCtxKey struct{}

// genericShapeBucketStoreClaim carries an atomic store-claim callback from
// match.go into ShapeBucketIndex ClaimNextOrdered callbacks so the store claim
// always succeeds BEFORE returning ShapeBucketClaimWon.
type genericShapeBucketStoreClaim struct {
	claim   func(cand *models.Mock) bool
	claimed *models.Mock
}

func withGenericShapeBucketStoreClaim(ctx context.Context, fn func(*models.Mock) bool) (context.Context, *genericShapeBucketStoreClaim) {
	sc := &genericShapeBucketStoreClaim{claim: fn}
	return context.WithValue(ctx, genericShapeBucketStoreClaimCtxKey{}, sc), sc
}

func genericShapeBucketStoreClaimOf(ctx context.Context) *genericShapeBucketStoreClaim {
	if ctx == nil {
		return nil
	}
	sc, _ := ctx.Value(genericShapeBucketStoreClaimCtxKey{}).(*genericShapeBucketStoreClaim)
	return sc
}

func formatGenericShapeBucketViewTag(prefix string, hasFilter bool, lists ...[]*models.Mock) string {
	var b strings.Builder
	b.WriteString(prefix)
	if hasFilter {
		b.WriteString(":flt=1")
	} else {
		b.WriteString(":flt=0")
	}
	// Constant-time immutable pool tag: avoids O(N) FNV hashing over 12k
	// mock names on every call while remaining distinct across pool updates.
	var totalN int
	var firstName, midName, lastName string
	for _, list := range lists {
		n := len(list)
		if n == 0 {
			continue
		}
		totalN += n
		if firstName == "" && list[0] != nil {
			firstName = list[0].Name
		}
		if m := list[n/2]; midName == "" && m != nil {
			midName = m.Name
		}
		if m := list[n-1]; m != nil {
			lastName = m.Name
		}
	}
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(totalN))
	b.WriteByte('|')
	b.WriteString(firstName)
	b.WriteByte('|')
	b.WriteString(midName)
	b.WriteByte('|')
	b.WriteString(lastName)
	return b.String()
}

// genericLiveLoginHash returns the live connection's login identity hash when
// available. Returning 0 when live login metadata is absent keeps tier-0
// ranking aligned with GenericShapeBucketLoginHash instead of hashing the test
// scope name against connection metadata.
func genericLiveLoginHash(_ integrations.MockMemDb) uint64 {
	return 0
}

// genericLiveMatchesInboundPair reports whether any non-empty slot of live is
// a sent/live value of a templatized inbound HTTP test request. Using
// LookupInboundRecHashes keeps ShapeBucketIndex active on real runs even when
// an open test carries unrelated inbound pairs, while still deferring calls
// whose live slots participate in an inbound pair.
func genericLiveMatchesInboundPair(live GenericShapeBucketLive, opts dynamicval.Options) bool {
	if opts.IsInboundPair == nil {
		return false
	}
	if opts.LookupInboundRecHashes == nil {
		return true
	}
	for _, sl := range live.Slots {
		if sl.IsNullOrAbsent || sl.Value == "" {
			continue
		}
		if len(opts.LookupInboundRecHashes(sl.Value)) > 0 {
			return true
		}
		if trimmed := strings.TrimSpace(sl.Value); trimmed != sl.Value && len(opts.LookupInboundRecHashes(trimmed)) > 0 {
			return true
		}
	}
	return false
}

// getOrBuildGenericShapeBucketIndex builds or fetches the shared view-scoped
// ShapeBucketIndex for live over lists. A 1-slot leader-local memo avoids
// parsing each mock twice between IsHidden and Extract.
func getOrBuildGenericShapeBucketIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	viewTag string,
	live GenericShapeBucketLive,
	filterFn func(*models.Mock) bool,
	lists ...[]*models.Mock,
) (*integrations.ShapeBucketIndex, bool) {
	// Default UUIDSafeInView=false for both SQL Server and Generic so boot and
	// unknown UUIDs are never refused unless explicitly opted in for recorded-UUID
	// exact lookup.
	return getOrBuildGenericShapeBucketIndexMode(ctx, db, viewTag, live, false, filterFn, lists...)
}

func genericShapeBucketEntryDisabled(db integrations.MockMemDb) bool {
	if db == nil {
		return true
	}
	rootDb := unwrapGenericBaseDB(db)
	if rootDb == nil {
		rootDb = db
	}
	return !integrations.ExactMatching(db) ||
		integrations.MockReplaySession(db) || integrations.MockReplaySession(rootDb) ||
		integrations.OwnRepeat(db) || integrations.OwnRepeat(rootDb)
}

func genericMockIsFixedTestWindowRow(m *models.Mock, sched *models.WindowSchedule) bool {
	if m == nil {
		return true
	}
	at := models.PlaceOf(m)
	if sched != nil && !at.IsZero() {
		return sched.Contains(at)
	}
	if m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Lifetime == models.LifetimeConnection {
		return false
	}
	if m.Spec.Metadata != nil {
		lt := m.Spec.Metadata[models.MetadataLifetimeKey]
		if lt == models.MetadataLifetimeSession || lt == models.MetadataLifetimeConnection {
			return false
		}
		if lt == models.MetadataLifetimePerTest {
			return true
		}
	}
	return m.TestModeInfo.IsFiltered
}

func getOrBuildGenericShapeBucketIndexMode(
	ctx context.Context,
	db integrations.MockMemDb,
	viewTag string,
	live GenericShapeBucketLive,
	uuidSafeInView bool,
	filterFn func(*models.Mock) bool,
	lists ...[]*models.Mock,
) (*integrations.ShapeBucketIndex, bool) {
	if db == nil || live.ShapeKey == "" || genericShapeBucketEntryDisabled(db) {
		return nil, false
	}
	rootDb := unwrapGenericBaseDB(db)
	if rootDb == nil {
		rootDb = db
	}
	if recGen, okRec := integrations.RecordedSetGenOf(db); !okRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return nil, false
	}
	var (
		memoMock   *models.Mock
		memoShape  string
		memoExt    integrations.ShapeBucketExtracted
		memoParsed bool
	)
	evalMemo := func(m *models.Mock) (string, integrations.ShapeBucketExtracted, bool) {
		if m != memoMock {
			memoMock = m
			memoShape, memoExt, memoParsed = extractGenericShapeBucketMockWithShape(m)
		}
		return memoShape, memoExt, memoParsed
	}

	_, hasWholeSet := rootDb.(integrations.AllRecordedSetRanger)
	sched := integrations.RecordedWindowScheduleOf(rootDb)
	effectiveTag := viewTag
	if filterFn == nil && hasWholeSet {
		if uuidSafeInView {
			effectiveTag = "whole:uuidsafe"
		} else {
			effectiveTag = "whole"
		}
	}

	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, db, integrations.ShapeBucketConfig{
		Kind:           models.GENERIC,
		SubKind:        genericShapeBucketSubKind,
		IsWrite:        live.IsWrite,
		UUIDSafeInView: uuidSafeInView,
		Shape:          live.ShapeKey,
		ViewTag:        effectiveTag,
		Stream: func(sctx context.Context, visit func(*models.Mock) bool) error {
			if filterFn == nil && hasWholeSet {
				count := 0
				var loadErr error
				whole, rerr := integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
					count++
					if count&255 == 0 && sctx != nil && sctx.Err() != nil {
						return false
					}
					m, lerr := load()
					if lerr != nil {
						loadErr = lerr
						return false
					}
					if m == nil || m.Kind != models.GENERIC {
						return true
					}
					return visit(m)
				})
				if loadErr != nil {
					return loadErr
				}
				if rerr != nil {
					return rerr
				}
				if sctx != nil && sctx.Err() != nil {
					return sctx.Err()
				}
				if whole {
					return nil
				}
			}
			for _, list := range lists {
				for i, m := range list {
					if i&255 == 0 && sctx != nil && sctx.Err() != nil {
						return sctx.Err()
					}
					if m == nil {
						continue
					}
					if filterFn != nil && !filterFn(m) {
						continue
					}
					if !visit(m) {
						return nil
					}
				}
			}
			return nil
		},
		IsHidden: func(m *models.Mock) bool {
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				return true
			}
			if genericMockIsFixedTestWindowRow(m, sched) {
				return true
			}
			if live.IsTDS && isTDSNonQueryProtocolMock(m) {
				return true
			}
			sh, _, parsed := evalMemo(m)
			// Skip recordings that cleanly parsed to a provably different shape.
			// Noisy, opaque, or unparsed mocks stay visible as Undecided=true.
			return parsed && sh != live.ShapeKey
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			_, ext, _ := evalMemo(m)
			return ext
		},
	})
	if err != nil || idx == nil || !idx.Complete || idx.Truncated {
		return nil, false
	}
	return idx, true
}

// isTDSNonQueryProtocolMock reports whether m's recorded request is a TDS
// protocol-phase / non-query packet (PRELOGIN 0x12, LOGIN7 0x10, SSPI 0x11,
// ATTENTION 0x06, TM 0x0e, etc.) that cannot match a TDS SQL Batch (0x01) or
// RPC Request (0x03) query.
func isTDSNonQueryProtocolMock(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Noise) > 0 || mocknoise.HasProvenMasks(m) {
		return false
	}
	raw, ok := mockRecordedRawBounded(m)
	if !ok || len(raw) < 8 {
		return false
	}
	pktType := raw[0]
	if pktType == 0x01 || pktType == 0x03 {
		return false
	}
	pktLen := int(raw[2])<<8 | int(raw[3])
	return pktLen >= 8 && pktLen <= len(raw) &&
		(pktType == 0x10 || pktType == 0x11 || pktType == 0x12 || pktType == 0x06 || pktType == 0x0e || pktType == 0x07)
}

func genericRefuseUnclearMode(db integrations.MockMemDb, live GenericShapeBucketLive, liveRaw []byte) integrations.ShapeBucketRefuseUnclearMode {
	if live.IsTDS || genericBeforeFirstTest(db) {
		return integrations.ShapeBucketRefuseUnclearOff
	}
	if len(liveRaw) == 0 || isGenericOutsideBrokerProtocolWrite(liveRaw) || isGenericOutsideHandshakeOrLogin(liveRaw) {
		return integrations.ShapeBucketRefuseUnclearOff
	}
	return integrations.ShapeBucketRefuseUnclearAlways
}

func makeGenericShapeBucketQueryOpts(
	ctx context.Context,
	db integrations.MockMemDb,
	baseOpts dynamicval.Options,
	loginHash uint64,
	presentPauseOnly bool,
) integrations.ShapeBucketQueryOpts {
	now := baseOpts.Now
	if now.IsZero() && db != nil {
		now = integrations.AppClockNow(db, time.Now())
	}
	appZone := baseOpts.AppZone
	if appZone == nil {
		appZone = integrations.AppZoneOf(ctx)
	}
	var curPause int
	var hasPause bool
	if db != nil {
		root := unwrapGenericBaseDB(db)
		if root == nil {
			root = db
		}
		curPause, _, hasPause = integrations.CurrentPauseIndex(root)
	}
	return integrations.ShapeBucketQueryOpts{
		Now:              now,
		AppZone:          appZone,
		LoginHash:        loginHash,
		CurPause:         curPause,
		HasCurPause:      hasPause,
		PresentPauseOnly: presentPauseOnly,
		BeforeFirstTest:  genericBeforeFirstTest(db),
		BaseDynamicOpts:  baseOpts,
	}
}

func resolveGenericPoolIdxByName(
	pool []*models.Mock,
	byName *map[string]int,
	recIdx uint32,
	name string,
) int {
	if int(recIdx) < len(pool) && pool[recIdx] != nil && pool[recIdx].Name == name {
		return int(recIdx)
	}
	if *byName == nil {
		m := make(map[string]int, len(pool))
		for i, mk := range pool {
			if mk != nil && mk.Name != "" {
				if _, exists := m[mk.Name]; !exists {
					m[mk.Name] = i
				}
			}
		}
		*byName = m
	}
	if idx, ok := (*byName)[name]; ok {
		return idx
	}
	return -1
}

func genericLiveHasDateOrUUID(live GenericShapeBucketLive) bool {
	for _, sl := range live.Slots {
		if sl.IsNullOrAbsent {
			continue
		}
		if sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUUID {
			return true
		}
	}
	return false
}

// tryGenericShapeBucketDynamicPreFilter narrows or O(1)-refuses large pools in
// findDynamicValMatchOutcomeInternalWithHintsServedBucket before scanning all
// recordings. Returns (handled=true, nil) on proved NeverRecorded,
// (handled=true, idxs) when narrowed to a small candidate slice, or
// (handled=false, nil) to continue on the normal path.
func tryGenericShapeBucketDynamicPreFilter(
	ctx context.Context,
	db integrations.MockMemDb,
	tcsMocks []*models.Mock,
	reqBuffs [][]byte,
	liveBytes []byte,
	livePrep *preparedGenericPayload,
	baseOpts dynamicval.Options,
	allowOutside bool,
	scopeHasBindings bool,
	servedFn func(*models.Mock) bool,
) (handled bool, narrowIdxs []int) {
	if shapeBucketFastPathBypassed() || db == nil || genericShapeBucketRAMTooSmall(db, len(tcsMocks)) {
		return false, nil
	}
	if livePrep == nil {
		return false, nil
	}
	// Restrict to outside/background pools (servedFn != nil or OutsideTestView)
	// so own-test unbound INSERT-then-SELECT heuristics stay untouched.
	if servedFn == nil && !integrations.OutsideTestView(db) {
		return false, nil
	}
	live, ok := ExtractGenericShapeBucketLive(reqBuffs, liveBytes, livePrep, genericLiveLoginHash(db))
	if !ok {
		return false, nil
	}
	if genericLiveMatchesInboundPair(live, baseOpts) {
		return false, nil
	}
	if scopeHasBindings {
		if echo, _, scopeKey, hasScope := getGenericDynamicEcho(db); echo != nil && echo.hasBoundLiveSlot(scopeKey, hasScope, live.Slots) {
			return false, nil
		}
	}
	// Non-date, non-UUID SQL Server reads (and app-start plain reads) stay on
	// sharedTDSDynIndex / normal matching with full SQL-batch parity.
	if (live.IsTDS || genericBeforeFirstTest(db)) && !genericLiveHasDateOrUUID(live) {
		return false, nil
	}
	tag := "dyn:ao=" + strconv.FormatBool(allowOutside)
	viewTag := formatGenericShapeBucketViewTag(tag, false, tcsMocks)
	idx, okIdx := getOrBuildGenericShapeBucketIndex(ctx, db, viewTag, live, nil, tcsMocks)
	if !okIdx {
		return false, nil
	}
	qOpts := makeGenericShapeBucketQueryOpts(ctx, db, baseOpts, live.LoginHash, false)
	qOpts.RefuseUnclear = genericRefuseUnclearMode(db, live, liveBytes)
	res, _, _ := genericQueryReadWithProvenWeekday(ctx, db, idx, live, qOpts, tcsMocks)
	noteGenericShapeBucketQuery(ctx, "dyn_prefilter", live, res)
	if res.UseSlowPath || res.GiantBucket {
		return false, nil
	}
	if res.NeverRecorded {
		if genericBeforeFirstTest(db) && live.IsWrite && !idx.AllAnswersHaveData && !isGenericOrTDSLockShape(liveBytes) {
			return false, nil
		}
		return true, nil
	}
	// Never turn 0 visible/unspent candidates into a hard refusal when
	// NeverRecorded is false; fall through to the normal matcher.
	if len(res.Candidates) == 0 {
		return false, nil
	}
	var byName map[string]int
	out := make([]int, 0, len(res.Candidates))
	for _, ri := range res.Candidates {
		pos := resolveGenericPoolIdxByName(tcsMocks, &byName, ri, idx.RecName(ri))
		if pos >= 0 {
			out = append(out, pos)
		}
	}
	if len(out) == 0 {
		return false, nil
	}
	return true, out
}

// tryGenericShapeBucketOutsideWrite handles O(1) safe-slot refusal and
// giant-bucket ClaimNextOrdered for outside changed writes before running the
// per-group loop in matchOutsideChangedWritePool.
func tryGenericShapeBucketOutsideWrite(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	livePrep *preparedGenericPayload,
	pool []*models.Mock,
	includeSpentBg bool,
	inOpenTest bool,
	atAppStart bool,
	scopeTag string,
	extraTag string,
	echo *genericDynamicEchoState,
	echoEpoch uint64,
	claimEpoch uint64,
	scopeKey genericDynamicScopeKey,
	hasScope bool,
	baseOpts dynamicval.Options,
	cache *genericOutsideCache,
	refused map[any]struct{},
	isGloballySpent func(*models.Mock) bool,
) (handled bool, matched *models.Mock, refusePause bool, bindings []genericDynamicBinding) {
	if shapeBucketFastPathBypassed() || mockDb == nil || livePrep == nil {
		return false, nil, false, nil
	}
	var spentBg []*models.Mock
	if includeSpentBg {
		spentBg = integrations.SpentBackground(mockDb, models.GENERIC)
	}
	if genericShapeBucketRAMTooSmall(mockDb, len(pool)+len(spentBg)) {
		return false, nil, false, nil
	}
	live, ok := ExtractGenericShapeBucketLive(reqBuff, liveRaw, livePrep, genericLiveLoginHash(mockDb))
	if !ok || !live.IsWrite {
		return false, nil, false, nil
	}
	if (isGenericOutsideBrokerProtocolWrite(liveRaw) || isGenericOutsideHandshakeOrLogin(liveRaw)) && !genericLiveHasDateOrUUID(live) {
		return false, nil, false, nil
	}
	if genericLiveMatchesInboundPair(live, baseOpts) || (echo != nil && echo.hasBoundLiveSlot(scopeKey, hasScope, live.Slots)) {
		return false, nil, false, nil
	}
	eligible := func(m *models.Mock) bool {
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			return false
		}
		return genericOutsideMockBelongsToNoTest(mockDb, m) || (inOpenTest && integrations.InBackground(mockDb, m.Name))
	}
	// Keep the shared index membership key-pure over the full pool+spentBg
	// slice (never baking inOpenTest-dependent filtering into the stored index)
	// and check per-candidate eligibility at query/claim time.
	tag := "ow:" + scopeTag + ":" + extraTag
	viewTag := formatGenericShapeBucketViewTag(tag, false, pool, spentBg)
	idx, okIdx := getOrBuildGenericShapeBucketIndexMode(ctx, mockDb, viewTag, live, false, nil, pool, spentBg)
	if !okIdx {
		return false, nil, false, nil
	}
	bigShape := idx.NumRecs > genericShapeBucketBigShapeThreshold && !atAppStart
	// Check NeverRecorded across ALL pauses first so a recording present only
	// in another pause is never misclassified as NeverRecorded.
	qOptsAll := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, false)
	qOptsAll.RefuseUnclear = genericRefuseUnclearMode(mockDb, live, liveRaw)
	if live.IsTDS && idx.AllAnswersHaveData && !atAppStart {
		qOptsAll.RefuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
	}
	resAll := idx.Query(live.Slots, qOptsAll)
	noteGenericShapeBucketQuery(ctx, "outside_write_all", live, resAll)
	if resAll.UseSlowPath {
		// Never refuse because the index is unusable; return unhandled so
		// matchOutsideChangedWritePool runs its singleflight shared scan once
		// per shape.
		return false, nil, false, nil
	}
	if resAll.NeverRecorded {
		if idx.NumRecs == 0 || (atAppStart && !idx.AllAnswersHaveData && !isGenericOrTDSLockShape(liveRaw)) {
			return false, nil, false, nil
		}
		return true, nil, true, nil
	}
	// INBOX 17:11 #4 / DecideInOpenTestOutsideChangedCall:
	// in an open test that has already answered its own writes of this shape,
	// a data-bearing write shape (>= 2 outside recordings) with a new app-made
	// UUID must refuse rather than borrowing an outside recording's
	// data-bearing answer (e.g. wrote-<other-uuid>), matching small-set parity.
	if inOpenTest && idx.AllAnswersHaveData && idx.NumRecs >= 2 &&
		genericLiveHasUUIDSlot(live.Slots) && !liveReadHasKnownRecordedUUID(live.Slots, baseOpts) &&
		genericOpenTestAnsweredOwnShape(mockDb, live.ShapeKey) {
		return true, nil, true, nil
	}

	presentOnly := !inOpenTest && !atAppStart
	qOpts := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, presentOnly)
	qOpts.RefuseUnclear = qOptsAll.RefuseUnclear
	qOpts.RefuseUnknownUUID = qOptsAll.RefuseUnknownUUID
	res := resAll
	if presentOnly {
		res = idx.Query(live.Slots, qOpts)
		noteGenericShapeBucketQuery(ctx, "outside_write_pause", live, res)
		if res.UseSlowPath {
			return false, nil, false, nil
		}
		if res.NeverRecorded {
			if !idx.AllAnswersHaveData {
				// Pause wrap (small and big sets alike): when the present pause
				// has no recordings for a bare-receipt heartbeat/lock write,
				// wrap from the front in recorded order.
				qOpts = qOptsAll
				res = resAll
			} else if bigShape {
				return true, nil, true, nil
			} else {
				// Matching recordings exist in another pause, not in the present
				// pause; fall through to DecideOutsideChangedCall.
				return false, nil, false, nil
			}
		}
	}

	liveHasDate := false
	for p, sl := range live.Slots {
		if idx.PosIsDate(p) {
			liveHasDate = true
			if !atAppStart {
				if pd := integrations.ParseShapeBucketDate(sl.Value, 0); pd.Kind == 1 || pd.Kind == 2 {
					// SameClockDistance and AdmitBareReceiptWriteDiffWithOptions
					// have a 400-day maximum shift bound; if the complete date
					// index proves zero recordings exist within +-402 days of
					// liveDay (e.g. 2019 against 2026 recordings), refuse O(log N).
					if hits, complete := idx.ProbeDateDayRangeComplete(p, pd.DayEpoch-402, pd.DayEpoch+402); complete && len(hits) == 0 {
						return true, nil, true, nil
					}
				}
			}
		}
	}

	allMocks := pool
	if len(spentBg) > 0 {
		allMocks = make([]*models.Mock, 0, len(pool)+len(spentBg))
		allMocks = append(allMocks, pool...)
		allMocks = append(allMocks, spentBg...)
	}
	var byName map[string]int
	enforceBareReceiptAdmit := !isGenericOutsideBrokerProtocolWrite(liveRaw) &&
		!isGenericOutsideHandshakeOrLogin(liveRaw)
	isLockShape := isGenericOrTDSLockShape(liveRaw)

	if !res.GiantBucket {
		if liveHasDate && len(res.Candidates) > 0 {
			// Candidates are ordered by (login -> DateZoneRank -> pause -> recIdx).
			// Judge the best-ranked date candidate via the shared clock judge;
			// if it mismatches (e.g. a never-recorded 2019 date), refuse.
			limit := 1
			if live.LoginHash != 0 && len(res.Candidates) > 1 {
				limit = min(len(res.Candidates), 3)
			}
			allBadDate := true
			for ci := 0; ci < limit; ci++ {
				ri := res.Candidates[ci]
				pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, idx.RecName(ri))
				if pos < 0 || allMocks[pos] == nil {
					allBadDate = false
					break
				}
				if !genericCandidateDateMismatchesClock(ctx, allMocks[pos], live, qOpts, baseOpts) {
					allBadDate = false
					break
				}
			}
			if allBadDate {
				return true, nil, true, nil
			}
		}
		if !bigShape && idx.AllAnswersHaveData {
			return false, nil, false, nil
		}
		// Judge the indexed small-bucket candidates (for big shapes and for
		// small bare-receipt lock/heartbeat shapes so <= 256 and > 256 behave
		// identically).
		trySmallBucket := func(cands []uint32, reuseBareReceipt bool) (*models.Mock, []genericDynamicBinding, bool) {
			sawRefuse := false
			for _, ri := range cands {
				pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, idx.RecName(ri))
				if pos < 0 {
					continue
				}
				cand := allMocks[pos]
				if cand == nil || isRefusedMock(refused, cand) || (!reuseBareReceipt && isGloballySpent(cand)) || !eligible(cand) {
					continue
				}
				if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
					sawRefuse = true
					continue
				}
				recPrep := echo.getOrPrepareCandidate(cand, echoEpoch)
				if recPrep == nil {
					continue
				}
				noteGenericCandidateVisitForTest()
				opts := baseOpts
				opts.RecordedAt = cand.Spec.ReqTimestampMock
				work := 0
				mres := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, nil, nil, &work)
				if mres.aborted {
					break
				}
				if mres.verdict.refusedTDSWhereKey {
					sawRefuse = true
					continue
				}
				candIsBareReceipt := !idx.AllAnswersHaveData && genericMockIsBareReceipt(cand)
				if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, cand, mres) {
					sawRefuse = true
					continue
				}
				fits := mres.matched && !mres.opaqueBinaryDiff && mres.unclearReason != "binary_frame_diff" && mres.unclearReason != "token_count_unclear"
				if !fits && !enforceBareReceiptAdmit && inOpenTest && !idx.AllAnswersHaveData &&
					!mres.verdict.refusedTDSWhereKey && !mres.opaqueBinaryDiff &&
					genericReleasedWouldAnswer(cand, reqBuff) {
					fits = true
				}
				if !fits {
					continue
				}
				if mres.usedUnnamedPlainNumber && (idx.AllAnswersHaveData || !genericReleasedWouldAnswer(cand, reqBuff)) {
					sawRefuse = true
					continue
				}
				if reuseBareReceipt && !isLockShape && !genericReleasedWouldAnswer(cand, reqBuff) {
					continue
				}
				if ctx != nil && ctx.Err() != nil {
					return nil, nil, false
				}
				if !reuseBareReceipt {
					sc := genericShapeBucketStoreClaimOf(ctx)
					if sc != nil && sc.claim != nil {
						if !sc.claim(cand) {
							continue
						}
						sc.claimed = cand
					}
				} else if sc := genericShapeBucketStoreClaimOf(ctx); sc != nil {
					sc.claimed = cand
				}
				return cand, mres.bindings, false
			}
			return nil, nil, sawRefuse
		}
		if cand, binds, sawRef := trySmallBucket(res.Candidates, false); cand != nil {
			return true, cand, false, binds
		} else if !idx.AllAnswersHaveData {
			// Pause-exhausted wrap & bare-receipt reuse (same verdict for <= 256
			// and > 256 sets): when present pause is exhausted on a bare-receipt
			// write, try resAll unused first, then repeatable bare-receipt reuse.
			if presentOnly && resAll.GiantBucket {
				qOpts = qOptsAll
				res = resAll
			} else if presentOnly && len(resAll.Candidates) > 0 {
				if cand2, binds2, _ := trySmallBucket(resAll.Candidates, false); cand2 != nil {
					return true, cand2, false, binds2
				}
				if !sawRef {
					if cand3, binds3, _ := trySmallBucket(resAll.Candidates, true); cand3 != nil {
						return true, cand3, false, binds3
					}
				}
				if bigShape || sawRef {
					return true, nil, true, nil
				}
				return false, nil, false, nil
			} else if !sawRef && len(resAll.Candidates) > 0 {
				if cand3, binds3, _ := trySmallBucket(resAll.Candidates, true); cand3 != nil {
					return true, cand3, false, binds3
				}
				if bigShape {
					return true, nil, true, nil
				}
				return false, nil, false, nil
			} else {
				if bigShape || sawRef {
					return true, nil, true, nil
				}
				return false, nil, false, nil
			}
		} else {
			return true, nil, true, nil
		}
	}

	// If the live write carries an already-recorded UUID, match its own
	// recorded entry directly via an exact-UUID index on big shapes (so a
	// recorded call is never refused by giant-bucket limits) or fall through
	// on small shapes so the recorded UUID beats date.
	if liveReadHasKnownRecordedUUID(live.Slots, baseOpts) {
		if !bigShape {
			return false, nil, false, nil
		}
		exactTag := formatGenericShapeBucketViewTag(tag+":exact_uuid", false, pool, spentBg)
		if idxEx, okEx := getOrBuildGenericShapeBucketIndexMode(ctx, mockDb, exactTag, live, true, nil, pool, spentBg); okEx && idxEx.NumRecs > 0 {
			resEx := idxEx.Query(live.Slots, qOptsAll)
			noteGenericShapeBucketQuery(ctx, "outside_write_exact_uuid", live, resEx)
			if !resEx.UseSlowPath && !resEx.NeverRecorded && len(resEx.Candidates) > 0 {
				for _, ri := range resEx.Candidates {
					pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, idxEx.RecName(ri))
					if pos < 0 {
						continue
					}
					cand := allMocks[pos]
					if cand == nil || isRefusedMock(refused, cand) || isGloballySpent(cand) || !eligible(cand) {
						continue
					}
					recPrep := echo.getOrPrepareCandidate(cand, echoEpoch)
					if recPrep == nil {
						continue
					}
					noteGenericCandidateVisitForTest()
					opts := baseOpts
					opts.RecordedAt = cand.Spec.ReqTimestampMock
					work := 0
					mres := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, nil, nil, &work)
					if mres.aborted {
						break
					}
					candIsBareReceipt := !idxEx.AllAnswersHaveData && genericMockIsBareReceipt(cand)
					if mres.verdict.refusedTDSWhereKey || genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, cand, mres) {
						continue
					}
					fits := mres.matched && !mres.opaqueBinaryDiff && mres.unclearReason != "binary_frame_diff" && mres.unclearReason != "token_count_unclear"
					if !fits {
						continue
					}
					sc := genericShapeBucketStoreClaimOf(ctx)
					if sc != nil && sc.claim != nil {
						if !sc.claim(cand) {
							continue
						}
						sc.claimed = cand
					}
					return true, cand, false, mres.bindings
				}
			}
		}
	}
	// When a giant write bucket has a provably absent non-date, non-UUID slot
	// (e.g. a never-recorded 12-hex ID on MS-TDS INSERT ... OUTPUT or a wrong
	// lock name), judge ONLY the provably absent slot(s) against one
	// representative recording via ProbeSlotValuePresence (or the complete
	// recorded-value index when mixed all-digit hex IDs drop slot presence) so
	// 200 concurrent callers refuse in O(1) without ever hard-refusing a valid
	// call because another non-absent slot (e.g. a second lock name) differs on
	// that arbitrary representative.
	if !atAppStart && res.GiantBucket {
		var absentIdx []int
		var repRecIdx uint32
		hasRep := false
		pres := idx.ProbeSlotValuePresence(live.Slots, qOptsAll)
		if pres.Usable && pres.HasRepresentative {
			for p, st := range pres.States {
				if st == integrations.ShapeBucketSlotPresenceAbsent && p < len(live.Slots) &&
					live.Slots[p].Class != integrations.ShapeBucketSlotDate &&
					live.Slots[p].Class != integrations.ShapeBucketSlotUUID {
					absentIdx = append(absentIdx, p)
					repRecIdx = pres.RepresentativeRecIdx
					hasRep = true
				}
			}
		}
		if len(absentIdx) == 0 && !baseOpts.IndexIncomplete && baseOpts.IsKnownRecordedValue != nil && idx.NumRecs > 0 {
			for p, sl := range live.Slots {
				if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUUID {
					continue
				}
				if pres.Usable && p < len(pres.States) && pres.States[p] == integrations.ShapeBucketSlotPresencePresent {
					continue
				}
				v := strings.TrimSpace(sl.Value)
				if v == "" || isGenericUnsafeFieldName(sl.FieldName) {
					continue
				}
				if !baseOpts.IsKnownRecordedValue(v) {
					absentIdx = append(absentIdx, p)
					repRecIdx = 0
					hasRep = true
				}
			}
		}
		if len(absentIdx) > 0 && hasRep {
			repPos := resolveGenericPoolIdxByName(allMocks, &byName, repRecIdx, idx.RecName(repRecIdx))
			if repPos >= 0 && allMocks[repPos] != nil && len(allMocks[repPos].Noise) == 0 {
				repCand := allMocks[repPos]
				if _, repExt, okRep := extractGenericShapeBucketMockWithShape(repCand); okRep && len(repExt.Slots) == len(live.Slots) {
					repIsBare := !idx.AllAnswersHaveData && genericMockIsBareReceipt(repCand)
					tableCtx := extractGenericWriteTableContext(liveRaw)
					if tableCtx == "" && live.IsTDS && livePrep != nil {
						if ti := livePrep.getTDS(); ti != nil {
							if ti.batchSQLOK && ti.batchSQL != "" {
								tableCtx = extractGenericWriteTableContext([]byte(ti.batchSQL))
							} else if ti.rpcOK && ti.stmtIdx >= 0 && ti.stmtIdx < len(ti.rpc.params) {
								tableCtx = extractGenericWriteTableContext([]byte(ti.rpc.params[ti.stmtIdx].val))
							}
						}
					}
					for _, p := range absentIdx {
						recSl := repExt.Slots[p]
						liveSl := live.Slots[p]
						if recSl.IsNullOrAbsent || liveSl.IsNullOrAbsent || recSl.Value == "" || liveSl.Value == "" || recSl.Value == liveSl.Value {
							continue
						}
						qualField := liveSl.FieldName
						if qualField == "" {
							qualField = recSl.FieldName
						}
						if tableCtx != "" && qualField != "" && !strings.ContainsAny(qualField, "./:") {
							qualField = tableCtx + "." + qualField
						}
						slotOpts := baseOpts
						slotOpts.RecordedAt = repCand.Spec.ReqTimestampMock
						slotOpts.FieldName = qualField
						if repIsBare {
							if dynamicval.AdmitBareReceiptWriteDiffWithOptions(qualField, recSl.Value, liveSl.Value, slotOpts) {
								continue
							}
							if enforceBareReceiptAdmit || isLockShape {
								if !baseOpts.IndexIncomplete && !sameCrossZoneClock(qualField, recSl.Value, liveSl.Value, slotOpts) {
									return true, nil, true, nil
								}
							} else {
								continue
							}
						}
						verdict, _, _ := dynamicval.MatchFieldValueVerdict(qualField, recSl.Value, liveSl.Value, slotOpts)
						if verdict == dynamicval.VerdictDifferent {
							return true, nil, true, nil
						}
					}
				}
			}
		}
	}

	// Giant bucket (e.g. 6,000 bare-receipt UUID or TDS receipt writes):
	// claim the next unspent recording via ClaimNextOrderedDetailed with
	// MaxLooks: 64 (no local loop or counter).
	var wonMock *models.Mock
	var wonBindings []genericDynamicBinding
	var sawRealRefusal bool

	isNameSpent := func(name string) bool {
		if name == "" {
			return false
		}
		if echo != nil && echo.isOutsideWriteClaimed(claimEpoch, "name:"+name) {
			return true
		}
		if cache != nil && (cache.isDeleted(name) || cache.isUsed(name)) {
			return true
		}
		return integrations.OutsideUsedBetween(mockDb, name) || integrations.IsOutsidePoolUsed(mockDb, name)
	}
	makeTryClaim := func(reuseBareReceipt bool) func(recIdx uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
		return func(recIdx uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
			pos := resolveGenericPoolIdxByName(allMocks, &byName, recIdx, name)
			if pos < 0 {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			cand := allMocks[pos]
			if cand == nil {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			// Per-caller refusal must never poison shared spentBits.
			if isRefusedMock(refused, cand) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if !reuseBareReceipt && isGloballySpent(cand) {
				return integrations.ShapeBucketClaimAlreadySpent, nil
			}
			if !eligible(cand) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
				sawRealRefusal = true
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			recPrep := echo.getOrPrepareCandidate(cand, echoEpoch)
			if recPrep == nil {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			noteGenericCandidateVisitForTest()
			opts := baseOpts
			opts.RecordedAt = cand.Spec.ReqTimestampMock
			work := 0
			mres := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, nil, nil, &work)
			if mres.aborted {
				return integrations.ShapeBucketClaimStop, nil
			}
			if mres.verdict.refusedTDSWhereKey {
				sawRealRefusal = true
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			candIsBareReceipt := !idx.AllAnswersHaveData && genericMockIsBareReceipt(cand)
			if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, cand, mres) {
				sawRealRefusal = true
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			fits := mres.matched && !mres.opaqueBinaryDiff && mres.unclearReason != "binary_frame_diff" && mres.unclearReason != "token_count_unclear"
			if !fits && !enforceBareReceiptAdmit && inOpenTest && !idx.AllAnswersHaveData &&
				!mres.verdict.refusedTDSWhereKey && !mres.opaqueBinaryDiff &&
				genericReleasedWouldAnswer(cand, reqBuff) {
				fits = true
			}
			if !fits {
				sawRealRefusal = true
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if mres.usedUnnamedPlainNumber && (idx.AllAnswersHaveData || !genericReleasedWouldAnswer(cand, reqBuff)) {
				sawRealRefusal = true
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if reuseBareReceipt && !isLockShape && !genericReleasedWouldAnswer(cand, reqBuff) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if ctx != nil && ctx.Err() != nil {
				return integrations.ShapeBucketClaimStop, ctx.Err()
			}
			if !reuseBareReceipt {
				sc := genericShapeBucketStoreClaimOf(ctx)
				if sc != nil && sc.claim != nil {
					if !sc.claim(cand) {
						return integrations.ShapeBucketClaimAlreadySpent, nil
					}
					sc.claimed = cand
					wonMock = cand
					wonBindings = mres.bindings
					return integrations.ShapeBucketClaimWon, nil
				}
			} else if sc := genericShapeBucketStoreClaimOf(ctx); sc != nil {
				sc.claimed = cand
			}
			wonMock = cand
			wonBindings = mres.bindings
			return integrations.ShapeBucketClaimWonKeepUnspent, nil
		}
	}

	claimOpts := integrations.ShapeBucketClaimOpts{MaxLooks: 64}
	claimRes, err := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, live.Slots, qOpts, claimOpts, isNameSpent, makeTryClaim(false))
	if !claimRes.Won && err == nil &&
		claimRes.Outcome != integrations.ShapeBucketClaimOutcomeNotUsable &&
		claimRes.Outcome != integrations.ShapeBucketClaimOutcomeWindowEnded &&
		presentOnly && !idx.AllAnswersHaveData {
		// Pause-exhausted wrap (same verdict for <= 256 and > 256 sets): when
		// the present pause is exhausted on a bare-receipt write, continue from
		// the front in recorded order.
		claimRes, err = idx.ClaimNextOrderedDetailed(ctx, resAll.BucketSig, live.Slots, qOptsAll, claimOpts, isNameSpent, makeTryClaim(false))
	}
	if !claimRes.Won && err == nil && !idx.AllAnswersHaveData &&
		(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
			claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNoCandidates ||
			(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded && !sawRealRefusal)) {
		// Bare-receipt writes (heartbeats, lock renewals) reuse fitting
		// recordings once all unused recordings in the current view are spent.
		reuseOpts := integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}
		claimRes, err = idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, live.Slots, qOpts, reuseOpts, nil, makeTryClaim(true))
		if !claimRes.Won && err == nil && presentOnly {
			claimRes, err = idx.ClaimNextOrderedDetailed(ctx, resAll.BucketSig, live.Slots, qOptsAll, reuseOpts, nil, makeTryClaim(true))
		}
	}
	if claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNotUsable ||
		(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded && !sawRealRefusal) {
		return false, nil, false, nil
	}
	if err != nil || !claimRes.Won || wonMock == nil {
		if bigShape {
			return true, nil, true, nil
		}
		return false, nil, false, nil
	}
	return true, wonMock, false, wonBindings
}

// isGenericOrTDSLockShape reports whether liveRaw targets a distributed lock
// table (decoding UTF-16LE MS-TDS SQL text when present).
func isGenericOrTDSLockShape(liveRaw []byte) bool {
	if len(liveRaw) == 0 {
		return false
	}
	if sqlHint := extractOutsideReadSQLTemplate(liveRaw); sqlHint != "" && integrations.ClassifyLockShape(sqlHint, sqlHint) {
		return true
	}
	payload := string(liveRaw)
	target := extractGenericWriteTableContext(liveRaw)
	if target == "" {
		target = payload
	}
	return integrations.ClassifyLockShape(target, payload)
}

// genericLiveWeekdayImpossibleForDate reports whether live carries a weekday
// slot whose value cannot match live's calendar date (or nowAt) under any
// weekday numbering/naming convention (0-based, ISO 1..7, SQL DATEFIRST 7, or
// English weekday names).
func genericLiveWeekdayImpossibleForDate(live GenericShapeBucketLive, nowAt time.Time, zone *time.Location) bool {
	var liveCallDate time.Time
	hasCallDate := false
	for _, sl := range live.Slots {
		if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotDate {
			continue
		}
		if pd := integrations.ParseShapeBucketDate(sl.Value, 0); pd.Kind == 1 || pd.Kind == 2 {
			liveCallDate = time.Unix(int64(pd.DayEpoch)*86400, 0).UTC()
			hasCallDate = true
			break
		}
	}
	refTime := liveCallDate
	refZone := time.UTC
	if !hasCallDate {
		if nowAt.IsZero() {
			return false
		}
		refTime = nowAt
		refZone = zone
	}
	for _, sl := range live.Slots {
		if sl.IsNullOrAbsent {
			continue
		}
		val := strings.TrimSpace(sl.Value)
		if val == "" {
			continue
		}
		if !isTDSWeekdayFieldName(sl.FieldName) {
			continue
		}
		if !tdsWeekdayPairFitsDates("", time.Time{}, val, refTime, refZone) {
			return true
		}
	}
	return false
}

type genericProvenWeekdayShapeKey struct {
	shapeKey  string
	recSetGen uint64
}

type genericProvenWeekdayProof struct {
	slotCount   int
	provenSlots []bool
	convMasks   []uint8
	recDigits   [][]string
	aborted     bool
	done        chan struct{}
}

func tdsWeekdayConvMask(val string, d time.Time) uint8 {
	val = strings.TrimSpace(val)
	if len(val) != 1 || val[0] < '0' || val[0] > '7' {
		return 0
	}
	n := int(val[0] - '0')
	wd := d.UTC().Weekday()
	var mask uint8
	if n == int(wd) {
		mask |= 1 << 0
	}
	if n == tdsWeekdayISO(wd) {
		mask |= 1 << 1
	}
	if n == int(wd)+1 {
		mask |= 1 << 2
	}
	return mask
}

func isUnnamedOrPositionalGenericField(isTDS bool, field string) bool {
	if isTDS {
		return isTDSUnnamedOrPositionalField(field)
	}
	f := strings.ToLower(strings.TrimSpace(field))
	if f == "" {
		return true
	}
	if strings.HasPrefix(f, "arg") && len(f) > 3 {
		for i := 3; i < len(f); i++ {
			if f[i] < '0' || f[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func genericSlotsFirstCalendarDate(slots []integrations.ShapeBucketSlot) (time.Time, int32, bool) {
	for _, sl := range slots {
		if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotDate {
			continue
		}
		if pd := integrations.ParseShapeBucketDate(sl.Value, 0); pd.Kind == 1 || pd.Kind == 2 {
			return time.Unix(int64(pd.DayEpoch)*86400, 0).UTC(), pd.DayEpoch, true
		}
	}
	return time.Time{}, 0, false
}

func genericLiveHasUnnamedDigitBesideDate(live GenericShapeBucketLive) bool {
	if live.IsWrite || live.ShapeKey == "" {
		return false
	}
	if _, _, ok := genericSlotsFirstCalendarDate(live.Slots); !ok {
		return false
	}
	for _, sl := range live.Slots {
		if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotPlain {
			continue
		}
		if isUnnamedOrPositionalGenericField(live.IsTDS, sl.FieldName) && isSingleDigitWeekdayVal(sl.Value) {
			return true
		}
	}
	return false
}

// getOrComputeGenericProvenWeekdayProof implements the unified shape-level
// proof for unnamed single digits beside a calendar date: a bare digit without
// a weekday field name counts as a weekday ONLY when EVERY recording of the
// shape carries that recording's own date's weekday at that slot AND there are
// at least two recordings differing in calendar day or in another non-date ID
// slot. Cached once per staging epoch and shape key (no walk per call).
func getOrComputeGenericProvenWeekdayProof(
	ctx context.Context,
	db integrations.MockMemDb,
	live GenericShapeBucketLive,
	fallbackLists ...[]*models.Mock,
) *genericProvenWeekdayProof {
	if !genericLiveHasUnnamedDigitBesideDate(live) {
		return nil
	}
	var (
		echo      *genericDynamicEchoState
		echoEpoch uint64
		recGen    uint64
		cacheKey  genericProvenWeekdayShapeKey
	)
	if db != nil {
		echo, echoEpoch, _, _ = getGenericDynamicEcho(db)
		if g, okG := integrations.RecordedSetGenOf(db); okG {
			recGen = g
		}
		if echo != nil {
			cacheKey = genericProvenWeekdayShapeKey{shapeKey: live.ShapeKey, recSetGen: recGen}
			for retry := 0; retry < 2; retry++ {
				echo.mu.Lock()
				if echo.epoch == echoEpoch && echo.provenWeekdayShapes != nil {
					if existing, ok := echo.provenWeekdayShapes[cacheKey]; ok {
						echo.mu.Unlock()
						if ctx != nil {
							select {
							case <-existing.done:
							case <-ctx.Done():
								return nil
							}
						} else {
							<-existing.done
						}
						if existing.aborted && (ctx == nil || ctx.Err() == nil) {
							continue
						}
						return existing
					}
				}
				entry := &genericProvenWeekdayProof{
					slotCount: len(live.Slots),
					done:      make(chan struct{}),
				}
				if echo.epoch == echoEpoch {
					if echo.provenWeekdayShapes == nil {
						echo.provenWeekdayShapes = make(map[genericProvenWeekdayShapeKey]*genericProvenWeekdayProof, 8)
					}
					if len(echo.provenWeekdayShapes) < 256 {
						echo.provenWeekdayShapes[cacheKey] = entry
					}
				}
				echo.mu.Unlock()
				completed := computeGenericProvenWeekdayProofInto(ctx, db, live, entry, fallbackLists...)
				if !completed {
					entry.aborted = true
					echo.mu.Lock()
					if echo.epoch == echoEpoch && echo.provenWeekdayShapes != nil && echo.provenWeekdayShapes[cacheKey] == entry {
						delete(echo.provenWeekdayShapes, cacheKey)
					}
					echo.mu.Unlock()
				}
				close(entry.done)
				return entry
			}
			return nil
		}
	}
	entry := &genericProvenWeekdayProof{slotCount: len(live.Slots)}
	computeGenericProvenWeekdayProofInto(ctx, db, live, entry, fallbackLists...)
	return entry
}

func computeGenericProvenWeekdayProofInto(
	ctx context.Context,
	db integrations.MockMemDb,
	live GenericShapeBucketLive,
	out *genericProvenWeekdayProof,
	fallbackLists ...[]*models.Mock,
) bool {
	nSlots := len(live.Slots)
	candSlot := make([]bool, nSlots)
	convMask := make([]uint8, nSlots)
	anyCand := false
	for p, sl := range live.Slots {
		if !sl.IsNullOrAbsent && sl.Class == integrations.ShapeBucketSlotPlain &&
			isUnnamedOrPositionalGenericField(live.IsTDS, sl.FieldName) {
			candSlot[p] = true
			convMask[p] = 0x7
			anyCand = true
		}
	}
	if !anyCand {
		return true
	}
	firstOtherHash := make([]uint64, nSlots)
	hasFirstOther := make([]bool, nSlots)
	twoOtherIDs := make([]bool, nSlots)
	digitSets := make([]map[string]struct{}, nSlots)
	recCount := 0
	var firstDay int32
	hasFirstDay := false
	twoDays := false

	visitMock := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return true
		}
		if live.IsTDS && isTDSNonQueryProtocolMock(m) {
			return true
		}
		sh, ext, parsed := extractGenericShapeBucketMockWithShape(m)
		if !parsed || sh != live.ShapeKey {
			return true
		}
		if ext.Undecided || len(ext.Slots) != nSlots {
			for p := range convMask {
				convMask[p] = 0
			}
			return false
		}
		recCount++
		recDate, recDay, hasRecDate := genericSlotsFirstCalendarDate(ext.Slots)
		if !hasRecDate {
			for p := range convMask {
				convMask[p] = 0
			}
			return false
		}
		if !hasFirstDay {
			firstDay = recDay
			hasFirstDay = true
		} else if recDay != firstDay {
			twoDays = true
		}
		anyStillFit := false
		for p := 0; p < nSlots; p++ {
			if !candSlot[p] || convMask[p] == 0 {
				continue
			}
			rsl := ext.Slots[p]
			rv := strings.TrimSpace(rsl.Value)
			if rsl.IsNullOrAbsent {
				convMask[p] = 0
				continue
			}
			convMask[p] &= tdsWeekdayConvMask(rv, recDate)
			if convMask[p] == 0 {
				continue
			}
			anyStillFit = true
			if digitSets[p] == nil {
				digitSets[p] = make(map[string]struct{}, 2)
			}
			digitSets[p][rv] = struct{}{}
			if !twoOtherIDs[p] {
				h := fnv.New64a()
				for q, qsl := range ext.Slots {
					if q == p || qsl.Class == integrations.ShapeBucketSlotDate {
						continue
					}
					if candSlot[q] && strings.TrimSpace(qsl.Value) == rv {
						continue
					}
					_, _ = h.Write([]byte(strings.TrimSpace(qsl.Value)))
					_, _ = h.Write([]byte{0})
				}
				sum := h.Sum64()
				if !hasFirstOther[p] {
					firstOtherHash[p] = sum
					hasFirstOther[p] = true
				} else if sum != firstOtherHash[p] {
					twoOtherIDs[p] = true
				}
			}
		}
		return anyStillFit
	}

	usedWhole := false
	aborted := false
	if db != nil {
		rootDb := unwrapGenericBaseDB(db)
		if rootDb == nil {
			rootDb = db
		}
		if _, okWhole := rootDb.(integrations.AllRecordedSetRanger); okWhole {
			count := 0
			var loadErr error
			whole, rerr := integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
				count++
				if count&255 == 0 && ctx != nil && ctx.Err() != nil {
					aborted = true
					return false
				}
				m, lerr := load()
				if lerr != nil {
					loadErr = lerr
					return false
				}
				if m == nil {
					return true
				}
				return visitMock(m)
			})
			if aborted || loadErr != nil || rerr != nil || (ctx != nil && ctx.Err() != nil) {
				return false
			}
			if whole {
				usedWhole = true
			}
		}
	}
	if !usedWhole {
		for _, list := range fallbackLists {
			for i, m := range list {
				if i&255 == 0 && ctx != nil && ctx.Err() != nil {
					return false
				}
				if !visitMock(m) {
					break
				}
			}
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if recCount < 2 {
		return true
	}
	var proven []bool
	var masks []uint8
	var digits [][]string
	for p := 0; p < nSlots; p++ {
		if !candSlot[p] || convMask[p] == 0 || (!twoDays && !twoOtherIDs[p]) || len(digitSets[p]) == 0 {
			continue
		}
		if proven == nil {
			proven = make([]bool, nSlots)
			masks = make([]uint8, nSlots)
			digits = make([][]string, nSlots)
		}
		proven[p] = true
		masks[p] = convMask[p]
		ds := make([]string, 0, len(digitSets[p]))
		for d := range digitSets[p] {
			ds = append(ds, d)
		}
		slices.Sort(ds)
		digits[p] = ds
	}
	out.provenSlots = proven
	out.convMasks = masks
	out.recDigits = digits
	return true
}

// genericSlotProvenUnnamedWeekdayForRaw answers outside_rule_a using the exact
// same staging-cached shape proof used by ShapeBucketIndex, matching the
// specific slot position/field so an unrecorded ID slot whose value equals a
// live weekday digit can never alias onto a proven weekday slot.
func genericSlotProvenUnnamedWeekdayForRaw(
	db integrations.MockMemDb,
	liveRaw []byte,
	slotIdx int,
	slotCount int,
	slotField string,
	liveVal string,
	allCands []*models.Mock,
) bool {
	if len(liveRaw) == 0 || !isSingleDigitWeekdayVal(liveVal) {
		return false
	}
	live, ok := ExtractGenericShapeBucketLive([][]byte{liveRaw}, liveRaw, nil, genericLiveLoginHash(db))
	if !ok || live.IsWrite {
		return false
	}
	liveDate, _, hasDate := genericSlotsFirstCalendarDate(live.Slots)
	if !hasDate {
		return false
	}
	proof := getOrComputeGenericProvenWeekdayProof(context.Background(), db, live, allCands)
	if proof == nil || len(proof.provenSlots) != len(live.Slots) {
		return false
	}
	trimmed := strings.TrimSpace(liveVal)
	normField := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(slotField)), "@")
	slotFits := func(p int, checkField bool) bool {
		if p < 0 || p >= len(live.Slots) || !proof.provenSlots[p] {
			return false
		}
		if strings.TrimSpace(live.Slots[p].Value) != trimmed {
			return false
		}
		if tdsWeekdayConvMask(trimmed, liveDate)&proof.convMasks[p] == 0 {
			return false
		}
		if checkField {
			pField := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(live.Slots[p].FieldName)), "@")
			return pField == normField
		}
		return isUnnamedOrPositionalGenericField(live.IsTDS, live.Slots[p].FieldName)
	}
	if slotCount == len(live.Slots) && slotIdx >= 0 && slotIdx < len(live.Slots) {
		return slotFits(slotIdx, false)
	}
	if normField == "" {
		return false
	}
	for p := range proof.provenSlots {
		if slotFits(p, true) {
			return true
		}
	}
	return false
}

// genericQueryReadWithProvenWeekday looks up live.Slots by exact plain ID
// first; ONLY if NeverRecorded and the staging-cached shape proof confirms an
// unnamed 1-digit weekday slot whose live digit fits live's calendar date,
// probes the proven recorded weekday digit(s) in the same ShapeBucketIndex.
func genericQueryReadWithProvenWeekday(
	ctx context.Context,
	db integrations.MockMemDb,
	idx *integrations.ShapeBucketIndex,
	live GenericShapeBucketLive,
	qOpts integrations.ShapeBucketQueryOpts,
	fallbackLists ...[]*models.Mock,
) (integrations.ShapeBucketQueryResult, []integrations.ShapeBucketSlot, []bool) {
	res := idx.Query(live.Slots, qOpts)
	if res.UseSlowPath || !res.NeverRecorded {
		return res, live.Slots, nil
	}
	if !genericLiveHasUnnamedDigitBesideDate(live) {
		return res, live.Slots, nil
	}
	liveDate, _, hasDate := genericSlotsFirstCalendarDate(live.Slots)
	if !hasDate {
		return res, live.Slots, nil
	}
	proof := getOrComputeGenericProvenWeekdayProof(ctx, db, live, fallbackLists...)
	if proof == nil || len(proof.provenSlots) != len(live.Slots) {
		return res, live.Slots, nil
	}
	var provenIdxs []int
	for p, isP := range proof.provenSlots {
		if !isP {
			continue
		}
		val := strings.TrimSpace(live.Slots[p].Value)
		if tdsWeekdayConvMask(val, liveDate)&proof.convMasks[p] == 0 {
			return res, live.Slots, nil
		}
		provenIdxs = append(provenIdxs, p)
	}
	if len(provenIdxs) == 0 {
		return res, live.Slots, nil
	}
	// Substitute recorded weekday digits into proven slot(s) (bounded to <= 8
	// probes, typically 1 for single-day recordings or <= 7 across all days).
	firstP := provenIdxs[0]
	for _, d := range proof.recDigits[firstP] {
		altSlots := make([]integrations.ShapeBucketSlot, len(live.Slots))
		copy(altSlots, live.Slots)
		okSub := true
		for _, p := range provenIdxs {
			sub := d
			if !slices.Contains(proof.recDigits[p], sub) {
				if len(proof.recDigits[p]) == 0 {
					okSub = false
					break
				}
				sub = proof.recDigits[p][0]
			}
			altSlots[p].Value = sub
		}
		if !okSub {
			continue
		}
		altRes := idx.Query(altSlots, qOpts)
		if !altRes.UseSlowPath && !altRes.NeverRecorded {
			return altRes, altSlots, proof.provenSlots
		}
	}
	return res, live.Slots, nil
}

// genericCandidateDateMismatchesClock asks the shared dynamicval judge and
// clock-zone rank whether any calendar date slot on live differs from cand's
// recorded date and fails clock-distance matching (e.g. a never-recorded 2019
// date beside a new UUID).
func genericCandidateDateMismatchesClock(
	ctx context.Context,
	cand *models.Mock,
	live GenericShapeBucketLive,
	qOpts integrations.ShapeBucketQueryOpts,
	baseOpts dynamicval.Options,
) bool {
	if cand == nil || qOpts.Now.IsZero() || cand.Spec.ReqTimestampMock.IsZero() {
		return false
	}
	ext := ExtractGenericShapeBucketMock(cand, live.ShapeKey)
	if ext.Undecided || len(ext.Slots) != len(live.Slots) {
		return false
	}
	judgeOpts := baseOpts
	judgeOpts.RecordedAt = cand.Spec.ReqTimestampMock
	judgeOpts.Now = qOpts.Now
	if judgeOpts.AppZone == nil {
		judgeOpts.AppZone = qOpts.AppZone
	}
	if judgeOpts.AppZone == nil && ctx != nil {
		judgeOpts.AppZone = integrations.AppZoneOf(ctx)
	}
	for p, lsl := range live.Slots {
		if lsl.Class != integrations.ShapeBucketSlotDate || lsl.IsNullOrAbsent {
			continue
		}
		rsl := ext.Slots[p]
		if rsl.IsNullOrAbsent {
			continue
		}
		if strings.TrimSpace(rsl.Value) == strings.TrimSpace(lsl.Value) {
			continue
		}
		v, _, _ := dynamicval.MatchFieldValueVerdict(lsl.FieldName, rsl.Value, lsl.Value, judgeOpts)
		if v == dynamicval.VerdictDifferent {
			return true
		}
		rDate := integrations.ParseShapeBucketDate(rsl.Value, 0)
		lDate := integrations.ParseShapeBucketDate(lsl.Value, 0)
		if (rDate.Kind == 1 || rDate.Kind == 2) && (lDate.Kind == 1 || lDate.Kind == 2) && rDate.DayEpoch != lDate.DayEpoch {
			if integrations.ClockDateZoneRankParsed(rDate, lDate, cand.Spec.ReqTimestampMock, qOpts.Now, judgeOpts.AppZone) == dynamicval.DateZoneRankMismatch {
				return true
			}
		}
	}
	return false
}

// genericOutsideWriteNonClockDateRefused enforces the same non-clock date
// refusal on the non-index write path (pools < 16 mocks) so small and large
// pools refuse never-recorded dates like 2019-01-15 identically in gap & open.
func genericOutsideWriteNonClockDateRefused(
	ctx context.Context,
	liveRaw []byte,
	reqBuff [][]byte,
	livePrep *preparedGenericPayload,
	shapeCands []*models.Mock,
	baseOpts dynamicval.Options,
) bool {
	if len(shapeCands) == 0 || len(liveRaw) == 0 {
		return false
	}
	live, ok := ExtractGenericShapeBucketLive(reqBuff, liveRaw, livePrep, 0)
	if !ok || !live.IsWrite {
		return false
	}
	hasDate := false
	for _, sl := range live.Slots {
		if sl.Class == integrations.ShapeBucketSlotDate && !sl.IsNullOrAbsent {
			hasDate = true
			break
		}
	}
	if !hasDate {
		return false
	}
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now()
	}
	qOpts := integrations.ShapeBucketQueryOpts{
		Now:     now,
		AppZone: baseOpts.AppZone,
	}
	if qOpts.AppZone == nil && ctx != nil {
		qOpts.AppZone = integrations.AppZoneOf(ctx)
	}
	checked := 0
	for _, c := range shapeCands {
		if c == nil || len(c.Noise) > 0 {
			return false
		}
		if !genericCandidateDateMismatchesClock(ctx, c, live, qOpts, baseOpts) {
			return false
		}
		checked++
		if checked >= 16 {
			break
		}
	}
	return checked > 0
}

// tryGenericShapeBucketReadCanFastRefuse proves NeverRecorded in O(log N) for
// large outside read cohorts in matchOpenTestOutsideChangedRead, Last Door, and
// outsideRuleASecondLookWithMeta.
func tryGenericShapeBucketReadCanFastRefuse(
	ctx context.Context,
	db integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	baseOpts dynamicval.Options,
	viewPrefix string,
	lists ...[]*models.Mock,
) bool {
	if shapeBucketFastPathBypassed() || db == nil {
		return false
	}
	totalLen := 0
	for _, l := range lists {
		totalLen += len(l)
	}
	if genericShapeBucketRAMTooSmall(db, totalLen) {
		return false
	}
	live, ok := ExtractGenericShapeBucketLive(reqBuff, liveRaw, nil, genericLiveLoginHash(db))
	if !ok || live.IsWrite || ((live.IsTDS || genericBeforeFirstTest(db)) && !genericLiveHasDateOrUUID(live)) {
		return false
	}
	if genericLiveMatchesInboundPair(live, baseOpts) {
		return false
	}
	if echo, _, scopeKey, hasScope := getGenericDynamicEcho(db); echo != nil && echo.hasBoundLiveSlot(scopeKey, hasScope, live.Slots) {
		return false
	}
	viewTag := formatGenericShapeBucketViewTag(viewPrefix, false, lists...)
	idx, okIdx := getOrBuildGenericShapeBucketIndex(ctx, db, viewTag, live, nil, lists...)
	if !okIdx || idx.NumRecs == 0 {
		return false
	}
	qOpts := makeGenericShapeBucketQueryOpts(ctx, db, baseOpts, live.LoginHash, false)
	qOpts.RefuseUnclear = genericRefuseUnclearMode(db, live, liveRaw)
	res, _, _ := genericQueryReadWithProvenWeekday(ctx, db, idx, live, qOpts, lists...)
	noteGenericShapeBucketQuery(ctx, "read_fast_refuse_"+viewPrefix, live, res)
	if !res.UseSlowPath && res.NeverRecorded {
		return true
	}
	return false
}

func liveReadHasKnownRecordedUUID(slots []integrations.ShapeBucketSlot, opts dynamicval.Options) bool {
	if opts.IsKnownRecordedValue == nil && opts.IsKnownValue == nil {
		return false
	}
	for _, sl := range slots {
		if sl.Class != integrations.ShapeBucketSlotUUID || sl.IsNullOrAbsent {
			continue
		}
		v := strings.TrimSpace(sl.Value)
		if v == "" {
			continue
		}
		if opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(v) {
			return true
		}
		if opts.IsKnownValue != nil && opts.IsKnownValue(v) {
			return true
		}
	}
	return false
}

func genericLiveHasUUIDSlot(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if sl.Class == integrations.ShapeBucketSlotUUID && !sl.IsNullOrAbsent {
			return true
		}
	}
	return false
}

func genericLiveHasDateSlot(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if sl.Class == integrations.ShapeBucketSlotDate && !sl.IsNullOrAbsent {
			return true
		}
	}
	return false
}

// genericReadCandidateSafeSlotsMatch verifies every non-date, non-unsafe safe
// slot (and UUID slots when requireExactUUID is true) of cand against live so
// a 64-bit hash collision or an Undecided recording can never be served without
// matching the safe slots.
func genericReadCandidateSafeSlotsMatch(idx *integrations.ShapeBucketIndex, cand *models.Mock, live GenericShapeBucketLive, requireExactUUID bool, provenWeekday []bool) bool {
	if cand == nil || len(cand.Noise) > 0 || mocknoise.HasProvenMasks(cand) {
		return false
	}
	ext := ExtractGenericShapeBucketMock(cand, live.ShapeKey)
	if ext.Undecided || len(ext.Slots) != len(live.Slots) {
		return false
	}
	for p, lsl := range live.Slots {
		if lsl.Class == integrations.ShapeBucketSlotDate {
			continue
		}
		if lsl.Class == integrations.ShapeBucketSlotUnsafe {
			if isTDSWeekdayFieldName(lsl.FieldName) {
				continue
			}
			return false
		}
		if lsl.Class == integrations.ShapeBucketSlotPlain && p < len(provenWeekday) && provenWeekday[p] {
			recDate, _, okR := genericSlotsFirstCalendarDate(ext.Slots)
			liveDate, _, okL := genericSlotsFirstCalendarDate(live.Slots)
			if okR && okL && tdsWeekdayPairFitsDates(ext.Slots[p].Value, recDate, lsl.Value, liveDate, time.UTC) {
				continue
			}
			return false
		}
		if lsl.Class == integrations.ShapeBucketSlotUUID && !requireExactUUID {
			continue
		}
		if !requireExactUUID && idx != nil && idx.PosUnsafe(p) {
			continue
		}
		lh, okL := integrations.CanonicalShapeBucketHash(lsl)
		rh, okR := integrations.CanonicalShapeBucketHash(ext.Slots[p])
		if !okL || !okR || lh != rh {
			return false
		}
	}
	return true
}

func tryGenericShapeBucketClaimTDSRead(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	live GenericShapeBucketLive,
	querySlots []integrations.ShapeBucketSlot,
	provenWeekday []bool,
	idx *integrations.ShapeBucketIndex,
	res integrations.ShapeBucketQueryResult,
	qOpts integrations.ShapeBucketQueryOpts,
	allMocks []*models.Mock,
	refused map[any]struct{},
	baseOpts dynamicval.Options,
	requireExactUUID bool,
	checkBgMembership bool,
	candEligible func(*models.Mock) bool,
) (wonMock *models.Mock, refuseBadDate bool, windowEnded bool) {
	sentReq := newSentRequest(reqBuff)
	var byName map[string]int
	var poolCache *outsideRuleAPoolMetaCache
	if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil && len(allMocks) >= 16 {
		poolCache = echo.getOrBuildSharedRuleAPoolMeta(ctx, mockDb, echoEp, allMocks)
	}
	liveHasDate := genericLiveHasDateSlot(live.Slots)
	if genericLiveWeekdayImpossibleForDate(live, qOpts.Now, qOpts.AppZone) {
		return nil, true, false
	}
	sawRuleAFail := false
	sawOtherSkip := false
	// Repeatable reads never consume and never mark shared spentBits.
	tryClaim := func(recIdx uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
		pos := resolveGenericPoolIdxByName(allMocks, &byName, recIdx, name)
		if pos < 0 {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		cand := allMocks[pos]
		if cand == nil || len(cand.Spec.GenericResponses) == 0 {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		// Per-caller refusal must NEVER permanently mark shared spentBits.
		if isRefusedMock(refused, cand) {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		if candEligible != nil && !candEligible(cand) {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		if checkBgMembership && !integrations.InBackground(mockDb, cand.Name) && !genericOutsideMockBelongsToNoTest(mockDb, cand) {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		// Verify candidate safe slots (and UUID when requireExactUUID) directly
		// before checking clock distance and serving.
		noteGenericCandidateVisitForTest()
		if !genericReadCandidateSafeSlotsMatch(idx, cand, live, requireExactUUID, provenWeekday) {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
			sawRuleAFail = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		candOpts := baseOpts
		candOpts.RecordedAt = cand.Spec.ReqTimestampMock
		if candOpts.AppZone == nil {
			candOpts.AppZone = qOpts.AppZone
		}
		if !outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true) {
			sawRuleAFail = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		if ctx != nil && ctx.Err() != nil {
			return integrations.ShapeBucketClaimStop, ctx.Err()
		}
		wonMock = cand
		return integrations.ShapeBucketClaimWonKeepUnspent, nil
	}
	claimOpts := integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}
	claimRes, err := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, querySlots, qOpts, claimOpts, nil, tryClaim)
	if refuseBadDate {
		return nil, true, false
	}
	if (claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded && (sawRuleAFail || !sawOtherSkip)) ||
		(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll && sawRuleAFail && !sawOtherSkip) {
		return nil, false, true
	}
	if err != nil || !claimRes.Won || wonMock == nil {
		return nil, false, false
	}
	return wonMock, false, false
}

// tryGenericShapeBucketSharedReadFallback executes ONE shared read lookup per
// shape via RunShapeBucketSharedFallbackWithOpts when the index is unusable
// (truncated or slow-path) on a large pool (> 256 mocks), avoiding per-caller
// scans while never refusing merely because the index could not serve.
func tryGenericShapeBucketSharedReadFallback(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	live GenericShapeBucketLive,
	qOpts integrations.ShapeBucketQueryOpts,
	allMocks []*models.Mock,
	baseOpts dynamicval.Options,
	viewTag string,
	candEligible func(*models.Mock) bool,
) (handled bool, won *models.Mock) {
	if len(allMocks) <= genericShapeBucketBigShapeThreshold {
		return false, nil
	}
	extraKey := viewTag
	if len(liveRaw) > 0 {
		h := fnv.New64a()
		_, _ = h.Write(liveRaw)
		extraKey = viewTag + ":" + strconv.FormatUint(h.Sum64(), 16)
	}
	fbOpts := integrations.ShapeBucketFallbackOpts{
		LoginHash:        live.LoginHash,
		ExtraKey:         extraKey,
		CurPause:         qOpts.CurPause,
		HasCurPause:      qOpts.HasCurPause,
		PresentPauseOnly: qOpts.PresentPauseOnly,
		IsNothingThere: func(v any) bool {
			m, ok := v.(*models.Mock)
			return !ok || m == nil
		},
	}
	sentReq := newSentRequest(reqBuff)
	res, _, err := integrations.RunShapeBucketSharedFallbackWithOpts[*models.Mock](
		ctx, mockDb, models.GENERIC, live.ShapeKey, live.Slots, qOpts.Now, qOpts.AppZone, fbOpts, nil,
		func(fctx context.Context) (*models.Mock, error) {
			var poolCache *outsideRuleAPoolMetaCache
			if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil && len(allMocks) >= 16 {
				poolCache = echo.getOrBuildSharedRuleAPoolMeta(fctx, mockDb, echoEp, allMocks)
			}
			var firstFit *models.Mock
			for i, cand := range allMocks {
				if i&63 == 0 && fctx != nil && fctx.Err() != nil {
					return nil, fctx.Err()
				}
				if candEligible != nil && !candEligible(cand) {
					continue
				}
				if cand == nil || len(cand.Spec.GenericResponses) == 0 {
					continue
				}
				if recRaw, okR := mockRecordedRawBounded(cand); okR && len(liveRaw) > 0 && len(recRaw) == len(liveRaw) && string(recRaw) == string(liveRaw) {
					return cand, nil
				}
				if firstFit != nil {
					continue
				}
				candOpts := baseOpts
				candOpts.RecordedAt = cand.Spec.ReqTimestampMock
				if candOpts.AppZone == nil {
					candOpts.AppZone = qOpts.AppZone
				}
				if outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true) {
					firstFit = cand
				}
			}
			return firstFit, nil
		},
	)
	if err != nil || res == nil {
		return false, nil
	}
	return true, res
}

// tryGenericShapeBucketGapRead handles O(1) giant-bucket dated and UUID+date
// SQL Server reads and O(1) safe-slot/unclear refusal for Generic reads between
// tests, indexing only the immutable pool lists and filtering per-caller
// refusal/visibility at claim time.
func tryGenericShapeBucketGapRead(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	poolA []*models.Mock,
	poolB []*models.Mock,
	refused map[any]struct{},
	cache *genericOutsideCache,
	appStartCutoff time.Time,
	skipOwned bool,
	baseOpts dynamicval.Options,
	sitePrefix string,
) (handled bool, chosen *models.Mock) {
	if shapeBucketFastPathBypassed() || genericShapeBucketEntryDisabled(mockDb) || genericBeforeFirstTest(mockDb) || genericShapeBucketRAMTooSmall(mockDb, len(poolA)+len(poolB)) {
		return false, nil
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > maxGenericDynamicValBytes {
		return false, nil
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	live, ok := ExtractGenericShapeBucketLive(reqBuff, liveRaw, nil, genericLiveLoginHash(mockDb))
	if !ok || live.IsWrite {
		return false, nil
	}
	if genericLiveMatchesInboundPair(live, baseOpts) {
		return false, nil
	}
	if echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb); echo != nil && echo.hasBoundLiveSlot(scopeKey, hasScope, live.Slots) {
		return false, nil
	}
	allMocks := poolA
	if len(poolB) > 0 {
		allMocks = make([]*models.Mock, 0, len(poolA)+len(poolB))
		allMocks = append(allMocks, poolA...)
		allMocks = append(allMocks, poolB...)
	}
	hasUUID := genericLiveHasUUIDSlot(live.Slots)
	qOpts := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, false)
	qOpts.RefuseUnclear = genericRefuseUnclearMode(mockDb, live, liveRaw)
	sentReq := newSentRequest(reqBuff)
	candEligible := func(cand *models.Mock) bool {
		if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
			return false
		}
		if cache != nil && cache.isDeleted(cand.Name) {
			return false
		}
		if !appStartCutoff.IsZero() && !isBeforeAppStartCutoff(cand, appStartCutoff) {
			return false
		}
		if skipOwned && !genericBeforeFirstTest(mockDb) && outsideMockOwnedByTest(mockDb, cand) {
			return false
		}
		return true
	}

	beforeFirst := genericBeforeFirstTest(mockDb)
	bigExact := false
	// Step 1: exact-UUID / standard safe-slot view (UUIDSafeInView=true when
	// looking up a recorded UUID, false otherwise).
	exactTag := formatGenericShapeBucketViewTag(sitePrefix+":exact", false, poolA, poolB)
	if idxExact, okIdx := getOrBuildGenericShapeBucketIndexMode(ctx, mockDb, exactTag, live, hasUUID, nil, poolA, poolB); okIdx && idxExact.NumRecs > 0 {
		bigExact = idxExact.NumRecs > genericShapeBucketBigShapeThreshold && !beforeFirst
		resExact, exactSlots, provenWD := genericQueryReadWithProvenWeekday(ctx, mockDb, idxExact, live, qOpts, poolA, poolB)
		noteGenericShapeBucketQuery(ctx, sitePrefix+"_exact", live, resExact)
		if resExact.UseSlowPath {
			if bigExact {
				return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":exact_fb", candEligible)
			}
		} else {
			if resExact.NeverRecorded {
				if !hasUUID || !live.IsTDS {
					return true, nil
				}
				// For TDS reads with a new UUID, 3.13.23 answers 200/200; fall
				// through to the UUID-wildcard view below instead of refusing.
			} else if resExact.GiantBucket {
				won, refuseBad, winEnded := tryGenericShapeBucketClaimTDSRead(
					ctx, mockDb, reqBuff, liveRaw, live, exactSlots, provenWD, idxExact, resExact, qOpts,
					allMocks, refused, baseOpts, hasUUID, false, candEligible,
				)
				if refuseBad || (winEnded && (!live.IsTDS || !hasUUID)) {
					return true, nil
				}
				if won != nil {
					return true, won
				}
				if bigExact && !skipOwned && (!live.IsTDS || !hasUUID) {
					return true, nil
				}
			} else if len(resExact.Candidates) > 0 {
				var byName map[string]int
				var poolCache *outsideRuleAPoolMetaCache
				if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil && len(allMocks) >= 16 {
					poolCache = echo.getOrBuildSharedRuleAPoolMeta(ctx, mockDb, echoEp, allMocks)
				}
				liveHasDate := genericLiveHasDateSlot(live.Slots)
				sawRuleAFail := false
				sawOtherSkip := false
				for _, ri := range resExact.Candidates {
					pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, idxExact.RecName(ri))
					if pos < 0 {
						sawOtherSkip = true
						continue
					}
					cand := allMocks[pos]
					if !candEligible(cand) {
						sawOtherSkip = true
						continue
					}
					noteGenericCandidateVisitForTest()
					if !genericReadCandidateSafeSlotsMatch(idxExact, cand, live, hasUUID, provenWD) {
						sawOtherSkip = true
						continue
					}
					if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
						sawRuleAFail = true
						continue
					}
					candOpts := baseOpts
					candOpts.RecordedAt = cand.Spec.ReqTimestampMock
					if candOpts.AppZone == nil {
						candOpts.AppZone = qOpts.AppZone
					}
					if !outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true) {
						sawRuleAFail = true
						continue
					}
					return true, cand
				}
				if sawRuleAFail && !sawOtherSkip {
					return true, nil
				}
				if bigExact && !skipOwned && (!live.IsTDS || !hasUUID) {
					return true, nil
				}
			} else if bigExact && (!live.IsTDS || !hasUUID) {
				return true, nil
			}
		}
	} else if !okIdx && !beforeFirst && len(allMocks) > genericShapeBucketBigShapeThreshold && (ctx == nil || ctx.Err() == nil) {
		return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":exact_trunc", candEligible)
	}

	// Step 2: UUID-wildcard view (UUIDSafeInView=false) ONLY for new-UUID TDS
	// reads.
	if !live.IsTDS || !hasUUID || liveReadHasKnownRecordedUUID(live.Slots, baseOpts) {
		if bigExact && !skipOwned {
			return true, nil
		}
		return false, nil
	}
	wildTag := formatGenericShapeBucketViewTag(sitePrefix+":wild", false, poolA, poolB)
	idxWild, okWild := getOrBuildGenericShapeBucketIndexMode(ctx, mockDb, wildTag, live, false, nil, poolA, poolB)
	if !okWild || idxWild.NumRecs == 0 {
		if !okWild && !beforeFirst && len(allMocks) > genericShapeBucketBigShapeThreshold && (ctx == nil || ctx.Err() == nil) {
			return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":wild_trunc", candEligible)
		}
		if bigExact {
			return true, nil
		}
		return false, nil
	}
	bigWild := idxWild.NumRecs > genericShapeBucketBigShapeThreshold && !beforeFirst
	resWild := idxWild.Query(live.Slots, qOpts)
	noteGenericShapeBucketQuery(ctx, sitePrefix+"_wild", live, resWild)
	if resWild.UseSlowPath {
		if bigWild {
			return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":wild_fb", candEligible)
		}
		return false, nil
	}
	if resWild.NeverRecorded {
		return true, nil
	}
	if !resWild.GiantBucket {
		if bigWild {
			return true, nil
		}
		return false, nil
	}
	won, refuseBad, winEnded := tryGenericShapeBucketClaimTDSRead(
		ctx, mockDb, reqBuff, liveRaw, live, live.Slots, nil, idxWild, resWild, qOpts,
		allMocks, refused, baseOpts, false, false, candEligible,
	)
	if refuseBad || winEnded {
		return true, nil
	}
	if won != nil {
		return true, won
	}
	if bigWild {
		return true, nil
	}
	return false, nil
}

// tryGenericShapeBucketOpenRead handles O(1) safe-slot refusal AND O(1)
// giant-bucket ClaimNextOrderedRepeatable for open-test outside reads, indexing
// ONLY the immutable background pool bgUnf (never per-test ownUnf).
func tryGenericShapeBucketOpenRead(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	bgUnf []*models.Mock,
	_ []*models.Mock,
	refused map[any]struct{},
	baseOpts dynamicval.Options,
	presentOnly bool,
) (handled bool, resp []models.Payload, chosen *models.Mock, shapeKey string) {
	if shapeBucketFastPathBypassed() || genericShapeBucketEntryDisabled(mockDb) || genericBeforeFirstTest(mockDb) {
		return false, nil, nil, ""
	}
	if genericShapeBucketRAMTooSmall(mockDb, len(bgUnf)) {
		return false, nil, nil, ""
	}
	live, ok := ExtractGenericShapeBucketLive(reqBuff, liveRaw, nil, genericLiveLoginHash(mockDb))
	if !ok || live.IsWrite {
		return false, nil, nil, ""
	}
	if genericLiveMatchesInboundPair(live, baseOpts) {
		return false, nil, nil, ""
	}
	if echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb); echo != nil && echo.hasBoundLiveSlot(scopeKey, hasScope, live.Slots) {
		return false, nil, nil, ""
	}
	allMocks := bgUnf
	hasUUID := genericLiveHasUUIDSlot(live.Slots)
	qOptsAll := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, false)
	qOptsAll.RefuseUnclear = genericRefuseUnclearMode(mockDb, live, liveRaw)

	pickSmallBucketRead := func(
		idxUse *integrations.ShapeBucketIndex,
		resUse integrations.ShapeBucketQueryResult,
		qOptsUse integrations.ShapeBucketQueryOpts,
		requireExactUUID bool,
		provenWD []bool,
	) (won *models.Mock, refuseBad bool) {
		sentReq := newSentRequest(reqBuff)
		var byName map[string]int
		var poolCache *outsideRuleAPoolMetaCache
		if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil && len(allMocks) >= 16 {
			poolCache = echo.getOrBuildSharedRuleAPoolMeta(ctx, mockDb, echoEp, allMocks)
		}
		liveHasDate := genericLiveHasDateSlot(live.Slots)
		sawRuleAFail := false
		sawOtherSkip := false
		for _, ri := range resUse.Candidates {
			pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, idxUse.RecName(ri))
			if pos < 0 {
				sawOtherSkip = true
				continue
			}
			cand := allMocks[pos]
			if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
				sawOtherSkip = true
				continue
			}
			if !integrations.InBackground(mockDb, cand.Name) && !genericOutsideMockBelongsToNoTest(mockDb, cand) {
				sawOtherSkip = true
				continue
			}
			noteGenericCandidateVisitForTest()
			if !genericReadCandidateSafeSlotsMatch(idxUse, cand, live, requireExactUUID, provenWD) {
				sawOtherSkip = true
				continue
			}
			if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOptsUse, baseOpts) {
				sawRuleAFail = true
				continue
			}
			candOpts := baseOpts
			candOpts.RecordedAt = cand.Spec.ReqTimestampMock
			if candOpts.AppZone == nil {
				candOpts.AppZone = qOptsUse.AppZone
			}
			if !outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true) {
				sawRuleAFail = true
				continue
			}
			return cand, false
		}
		if sawRuleAFail && !sawOtherSkip {
			return nil, true
		}
		return nil, false
	}

	sawBigShape := false
	// Step 1: exact-UUID / safe-slot view (UUIDSafeInView=hasUUID) so recorded
	// UUIDs ("today" in mix12k) and non-TDS Generic reads hit their own bucket
	// directly in O(1) without per-caller slow walks. Small (<= 256) TDS open
	// reads stay on matchOpenTestOutsideChangedRead so pause-order consumption
	// stays identical between fast and full paths.
	if hasUUID || !live.IsTDS {
		exactTag := formatGenericShapeBucketViewTag("openread_exact:po="+strconv.FormatBool(presentOnly), false, bgUnf)
		if idxExact, okEx := getOrBuildGenericShapeBucketIndexMode(ctx, mockDb, exactTag, live, hasUUID, nil, bgUnf); okEx && idxExact.NumRecs > 0 {
			if idxExact.NumRecs > genericShapeBucketBigShapeThreshold {
				sawBigShape = true
			}
			resExAll, exSlots, exProvenWD := genericQueryReadWithProvenWeekday(ctx, mockDb, idxExact, live, qOptsAll, bgUnf)
			noteGenericShapeBucketQuery(ctx, "open_read_exact_all", live, resExAll)
			if !resExAll.UseSlowPath {
				if resExAll.NeverRecorded {
					if !live.IsTDS {
						return true, nil, nil, ""
					}
				} else {
					qOptsEx := qOptsAll
					resEx := resExAll
					if presentOnly {
						qOptsPause := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, true)
						qOptsPause.RefuseUnclear = qOptsAll.RefuseUnclear
						resPause := idxExact.Query(exSlots, qOptsPause)
						noteGenericShapeBucketQuery(ctx, "open_read_exact_pause", live, resPause)
						if !resPause.UseSlowPath && !resPause.NeverRecorded && (resPause.GiantBucket || len(resPause.Candidates) > 0) {
							qOptsEx = qOptsPause
							resEx = resPause
						}
					}
					if !resEx.UseSlowPath && !resEx.NeverRecorded {
						if resEx.GiantBucket {
							won, refuseBad, winEnded := tryGenericShapeBucketClaimTDSRead(
								ctx, mockDb, reqBuff, liveRaw, live, exSlots, exProvenWD, idxExact, resEx, qOptsEx,
								allMocks, refused, baseOpts, hasUUID, true, nil,
							)
							if refuseBad || (winEnded && (!live.IsTDS || !hasUUID)) {
								return true, nil, nil, ""
							}
							if won != nil {
								outResp := make([]models.Payload, len(won.Spec.GenericResponses))
								copy(outResp, won.Spec.GenericResponses)
								return true, outResp, won, live.ShapeKey
							}
						} else if len(resEx.Candidates) > 0 && (!live.IsTDS || sawBigShape || len(resEx.Candidates) > 16 || len(exProvenWD) > 0) {
							won, refuseBad := pickSmallBucketRead(idxExact, resEx, qOptsEx, hasUUID, exProvenWD)
							if refuseBad {
								return true, nil, nil, ""
							}
							if won != nil {
								outResp := make([]models.Payload, len(won.Spec.GenericResponses))
								copy(outResp, won.Spec.GenericResponses)
								return true, outResp, won, live.ShapeKey
							}
						}
					}
				}
			}
		}
	}

	tag := "openread:po=" + strconv.FormatBool(presentOnly)
	viewTag := formatGenericShapeBucketViewTag(tag, false, bgUnf)
	idx, okIdx := getOrBuildGenericShapeBucketIndexMode(ctx, mockDb, viewTag, live, false, nil, bgUnf)
	openEligible := func(cand *models.Mock) bool {
		if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
			return false
		}
		return integrations.InBackground(mockDb, cand.Name) || genericOutsideMockBelongsToNoTest(mockDb, cand)
	}
	if !okIdx || idx.NumRecs == 0 {
		if !okIdx && len(allMocks) > genericShapeBucketBigShapeThreshold && (ctx == nil || ctx.Err() == nil) {
			if fbH, fbWon := tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOptsAll, allMocks, baseOpts, "openread:trunc", openEligible); fbH {
				if fbWon != nil {
					outResp := make([]models.Payload, len(fbWon.Spec.GenericResponses))
					copy(outResp, fbWon.Spec.GenericResponses)
					return true, outResp, fbWon, live.ShapeKey
				}
				return true, nil, nil, ""
			}
		}
		return false, nil, nil, ""
	}
	if idx.NumRecs > genericShapeBucketBigShapeThreshold {
		sawBigShape = true
	}
	resAll, allSlots, provenWD := genericQueryReadWithProvenWeekday(ctx, mockDb, idx, live, qOptsAll, bgUnf)
	noteGenericShapeBucketQuery(ctx, "open_read_all", live, resAll)
	if resAll.UseSlowPath {
		if sawBigShape {
			if fbH, fbWon := tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOptsAll, allMocks, baseOpts, "openread:fb", openEligible); fbH {
				if fbWon != nil {
					outResp := make([]models.Payload, len(fbWon.Spec.GenericResponses))
					copy(outResp, fbWon.Spec.GenericResponses)
					return true, outResp, fbWon, live.ShapeKey
				}
				return true, nil, nil, ""
			}
		}
		return false, nil, nil, ""
	}
	if resAll.NeverRecorded {
		return true, nil, nil, ""
	}
	qOpts := qOptsAll
	res := resAll
	if presentOnly {
		qOptsPause := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, true)
		qOptsPause.RefuseUnclear = qOptsAll.RefuseUnclear
		resPause := idx.Query(allSlots, qOptsPause)
		noteGenericShapeBucketQuery(ctx, "open_read_pause", live, resPause)
		if !resPause.UseSlowPath && !resPause.NeverRecorded && (resPause.GiantBucket || len(resPause.Candidates) > 0) {
			qOpts = qOptsPause
			res = resPause
		}
	}
	if !live.IsTDS || liveReadHasKnownRecordedUUID(live.Slots, baseOpts) {
		return false, nil, nil, ""
	}
	if res.GiantBucket {
		won, refuseBad, winEnded := tryGenericShapeBucketClaimTDSRead(
			ctx, mockDb, reqBuff, liveRaw, live, allSlots, provenWD, idx, res, qOpts,
			allMocks, refused, baseOpts, false, true, nil,
		)
		if refuseBad || winEnded {
			return true, nil, nil, ""
		}
		if won == nil {
			return false, nil, nil, ""
		}
		outResp := make([]models.Payload, len(won.Spec.GenericResponses))
		copy(outResp, won.Spec.GenericResponses)
		return true, outResp, won, live.ShapeKey
	}
	if len(res.Candidates) > 0 && (!live.IsTDS || sawBigShape || len(res.Candidates) > 16 || len(provenWD) > 0) {
		won, refuseBad := pickSmallBucketRead(idx, res, qOpts, false, provenWD)
		if refuseBad {
			return true, nil, nil, ""
		}
		if won != nil {
			outResp := make([]models.Payload, len(won.Spec.GenericResponses))
			copy(outResp, won.Spec.GenericResponses)
			return true, outResp, won, live.ShapeKey
		}
	}
	if sawBigShape {
		return true, nil, nil, ""
	}
	return false, nil, nil, ""
}

func genericOpenTestAnsweredOwnShape(mockDb integrations.MockMemDb, shapeKey string) bool {
	if mockDb == nil || shapeKey == "" {
		return false
	}
	echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	if echo == nil || !hasScope {
		return false
	}
	for _, m := range echo.answeredOwnMocksSnapshot(scopeKey, hasScope) {
		if m == nil {
			continue
		}
		if recShape, _, ok := extractGenericShapeBucketMockWithShape(m); ok && recShape == shapeKey {
			return true
		}
	}
	return false
}
