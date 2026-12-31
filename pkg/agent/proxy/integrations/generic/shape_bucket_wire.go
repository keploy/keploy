package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash/fnv"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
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
	return getOrBuildGenericShapeBucketIndexModeWithAppMade(ctx, db, viewTag, live, uuidSafeInView, nil, filterFn, lists...)
}

func getOrBuildGenericWholeShapeBucketIndex(
	ctx context.Context,
	db, rootDb integrations.MockMemDb,
	allowRootReuse bool,
	cfg integrations.ShapeBucketConfig,
) (*integrations.ShapeBucketIndex, bool) {
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, db, cfg)
	if err == nil && (idx == nil || !idx.Complete) && allowRootReuse && db != rootDb && rootDb != nil && !genericBeforeFirstTest(db) && !genericBeforeFirstTest(rootDb) {
		if recGen, okRec := integrations.RecordedSetGenOf(db); okRec && recGen != 0 && integrations.KeptGeneration(recGen) {
			if rootRecGen, okRoot := integrations.RecordedSetGenOf(rootDb); okRoot && rootRecGen == recGen && integrations.KeptGeneration(rootRecGen) {
				idx, _, err = integrations.GetOrBuildShapeBucketIndex(ctx, rootDb, cfg)
			}
		}
	}
	if err != nil || idx == nil || !idx.Complete || idx.Truncated {
		return nil, false
	}
	return idx, true
}

func getOrBuildGenericShapeBucketIndexModeWithAppMade(
	ctx context.Context,
	db integrations.MockMemDb,
	viewTag string,
	live GenericShapeBucketLive,
	uuidSafeInView bool,
	appMade *genericShapeAppMadeInfo,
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
	recGen, okRec := integrations.RecordedSetGenOf(db)
	if !okRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return nil, false
	}
	secretMemo := newGenericShapeSecretMemo()
	var (
		memoMock      *models.Mock
		memoShape     string
		memoExt       integrations.ShapeBucketExtracted
		memoParsed    bool
		memoReqMasked bool
	)
	evalMemo := func(m *models.Mock) (string, integrations.ShapeBucketExtracted, bool, bool) {
		if m != memoMock {
			memoMock = m
			memoReqMasked = genericMockHasRequestMask(m)
			memoShape, memoExt, memoParsed = extractGenericShapeBucketMockWithShapeAndMemo(m, secretMemo)
		}
		return memoShape, memoExt, memoParsed, memoReqMasked
	}

	wildcardAM := uuidSafeInView && live.IsTDS && appMade.shouldWildcardInExactIndex()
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
	if wildcardAM {
		effectiveTag += ":am"
	}

	var sawStreamBuild bool
	var sawUnmarkedSameShape bool
	cfg := integrations.ShapeBucketConfig{
		Kind:           models.GENERIC,
		SubKind:        genericShapeBucketSubKind,
		IsWrite:        live.IsWrite,
		UUIDSafeInView: uuidSafeInView,
		Shape:          live.ShapeKey,
		ViewTag:        effectiveTag,
		Stream: func(sctx context.Context, visit func(*models.Mock) bool) error {
			sawStreamBuild = true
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
			if live.IsTDS && isTDSNonQueryProtocolMock(m) {
				return true
			}
			if genericMockIsFixedTestWindowRow(m, sched) {
				if !genericMockHasRequestMask(m) {
					sh, _, parsed, _ := evalMemo(m)
					if !parsed || sh == live.ShapeKey {
						sawUnmarkedSameShape = true
					}
				}
				return true
			}
			sh, ext, parsed, reqMasked := evalMemo(m)
			if !reqMasked && (!parsed || sh == live.ShapeKey) {
				sawUnmarkedSameShape = true
			}
			if reqMasked && (!parsed || ext.Undecided || !genericExtractedHasClearSafeSlotWithAppMade(ext, appMade)) {
				return true
			}
			// Skip recordings that cleanly parsed to a provably different shape.
			// Noisy, opaque, or unparsed mocks stay visible as Undecided=true.
			return parsed && sh != live.ShapeKey
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			_, ext, _, _ := evalMemo(m)
			if wildcardAM && !ext.Undecided && len(ext.Slots) > 0 {
				ext.Slots = applyGenericAppMadeUnsafeSlots(ext.Slots, appMade)
			}
			return ext
		},
	}
	if filterFn == nil && hasWholeSet && !cfg.IsWrite {
		return getOrBuildGenericWholeShapeBucketIndexByRecGenOpt(ctx, db, rootDb, cfg, func() bool {
			return sawStreamBuild && !sawUnmarkedSameShape
		})
	}
	return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, filterFn == nil && hasWholeSet, cfg)
}

// getOrBuildGenericAllUnmarkedShapeBucketIndex builds or reuses a whole-set
// unmarked ShapeBucketIndex across ALL pauses AND inside tests (including
// recordings on disk via RangeAllRecordedSet / RangeRecordedSet), hiding ONLY
// noise-marked recordings and different shapes. so a
// marked row steps aside O(1) when another unmarked recording of the same
// shape fits the live call (every non-date field equal, dates by clock rule).
func getOrBuildGenericAllUnmarkedShapeBucketIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	live GenericShapeBucketLive,
) (*integrations.ShapeBucketIndex, bool) {
	if db == nil || live.ShapeKey == "" || genericShapeBucketEntryDisabled(db) {
		return nil, false
	}
	rootDb := unwrapGenericBaseDB(db)
	if rootDb == nil {
		rootDb = db
	}
	recGen, okRec := integrations.RecordedSetGenOf(db)
	if !okRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return nil, false
	}
	_, hasAllSet := rootDb.(integrations.AllRecordedSetRanger)
	_, hasRecSet := rootDb.(integrations.RecordedSetRanger)
	if !hasAllSet && !hasRecSet {
		return nil, false
	}
	secretMemo := newGenericShapeSecretMemo()
	var (
		memoMock      *models.Mock
		memoShape     string
		memoExt       integrations.ShapeBucketExtracted
		memoParsed    bool
		memoReqMasked bool
	)
	evalMemo := func(m *models.Mock) (string, integrations.ShapeBucketExtracted, bool, bool) {
		if m != memoMock {
			memoMock = m
			memoReqMasked = genericMockHasRequestMask(m)
			memoShape, memoExt, memoParsed = extractGenericShapeBucketMockWithShapeAndMemo(m, secretMemo)
		}
		return memoShape, memoExt, memoParsed, memoReqMasked
	}
	cfgUnmarked := integrations.ShapeBucketConfig{
		Kind:    models.GENERIC,
		SubKind: genericShapeBucketSubKind,
		IsWrite: live.IsWrite,
		Shape:   live.ShapeKey,
		ViewTag: "whole:all_unmarked_2139",
		Stream: func(sctx context.Context, visit func(*models.Mock) bool) error {
			count := 0
			var loadErr error
			cb := func(_ string, load func() (*models.Mock, error)) bool {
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
			}
			var rerr error
			if hasAllSet {
				_, rerr = integrations.RangeAllRecordedSet(rootDb, cb)
			} else {
				_, rerr = integrations.RangeRecordedSet(rootDb, models.GENERIC, cb)
			}
			if loadErr != nil {
				return loadErr
			}
			return rerr
		},
		IsHidden: func(m *models.Mock) bool {
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				return true
			}
			if genericMockHasRequestMask(m) {
				return true
			}
			if live.IsTDS && isTDSNonQueryProtocolMock(m) {
				return true
			}
			sh, _, parsed, _ := evalMemo(m)
			return parsed && sh != live.ShapeKey
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			_, ext, _, _ := evalMemo(m)
			return ext
		},
	}
	if !cfgUnmarked.IsWrite {
		return getOrBuildGenericWholeShapeBucketIndexByRecGen(ctx, db, rootDb, cfgUnmarked)
	}
	return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, true, cfgUnmarked)
}

// getOrBuildGenericAllWithMaskedShapeBucketIndex builds or reuses a whole-set
// ShapeBucketIndex across ALL pauses AND tests (including request-masked
// recordings whose masked slots parse per-place as Unsafe while keeping clear
// sibling IDs indexed), falling back to bgPool when no RecordedSet ranger is
// present. Used by genericOpenOwnGuard so request-masked sets (e.g. masked
// email + clear customer_id) block foreign recorded customers from stealing
// the open test's own recordings in O(1).
func getOrBuildGenericAllWithMaskedShapeBucketIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	live GenericShapeBucketLive,
	bgPool []*models.Mock,
) (*integrations.ShapeBucketIndex, bool) {
	if db == nil || live.ShapeKey == "" || genericShapeBucketEntryDisabled(db) {
		return nil, false
	}
	if !isGenericComparableMockDb(db) {
		return nil, false
	}
	rootDb := unwrapGenericBaseDB(db)
	if rootDb == nil {
		rootDb = db
	}
	recGen, okRec := integrations.RecordedSetGenOf(db)
	_, hasAllSet := rootDb.(integrations.AllRecordedSetRanger)
	_, hasRecSet := rootDb.(integrations.RecordedSetRanger)
	useRecordedSet := okRec && recGen != 0 && integrations.KeptGeneration(recGen) && (hasAllSet || hasRecSet)
	if !useRecordedSet && len(bgPool) == 0 {
		return nil, false
	}
	secretMemo := newGenericShapeSecretMemo()
	var (
		memoMock   *models.Mock
		memoShape  string
		memoExt    integrations.ShapeBucketExtracted
		memoParsed bool
	)
	evalMemo := func(m *models.Mock) (string, integrations.ShapeBucketExtracted, bool) {
		if m != memoMock {
			memoMock = m
			memoShape, memoExt, memoParsed = extractGenericShapeBucketMockWithShapeAndMemo(m, secretMemo)
		}
		return memoShape, memoExt, memoParsed
	}
	cfgMaskedGuard := integrations.ShapeBucketConfig{
		Kind:    models.GENERIC,
		SubKind: genericShapeBucketSubKind,
		IsWrite: live.IsWrite,
		Shape:   live.ShapeKey,
		ViewTag: "whole:all_with_masked_open_guard",
		Stream: func(sctx context.Context, visit func(*models.Mock) bool) error {
			if useRecordedSet {
				count := 0
				var loadErr error
				cb := func(_ string, load func() (*models.Mock, error)) bool {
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
				}
				var rerr error
				if hasAllSet {
					_, rerr = integrations.RangeAllRecordedSet(rootDb, cb)
				} else {
					_, rerr = integrations.RangeRecordedSet(rootDb, models.GENERIC, cb)
				}
				if loadErr != nil {
					return loadErr
				}
				if rerr == nil && count > 0 {
					return nil
				}
			}
			for i, m := range bgPool {
				if i&255 == 0 && sctx != nil && sctx.Err() != nil {
					return sctx.Err()
				}
				if m == nil || m.Kind != models.GENERIC {
					continue
				}
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		IsHidden: func(m *models.Mock) bool {
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				return true
			}
			if live.IsTDS && isTDSNonQueryProtocolMock(m) {
				return true
			}
			sh, ext, parsed := evalMemo(m)
			return !parsed || ext.Undecided || sh != live.ShapeKey
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			_, ext, _ := evalMemo(m)
			return ext
		},
	}
	if useRecordedSet && !cfgMaskedGuard.IsWrite {
		return getOrBuildGenericWholeShapeBucketIndexByRecGen(ctx, db, rootDb, cfgMaskedGuard)
	}
	return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, useRecordedSet, cfgMaskedGuard)
}

func canonicalizeTDSHookedSlots(slots []integrations.ShapeBucketSlot, appMade *genericShapeAppMadeInfo) []integrations.ShapeBucketSlot {
	out := make([]integrations.ShapeBucketSlot, len(slots))
	copy(out, slots)
	for i := range out {
		if out[i].IsNullOrAbsent || out[i].Class == integrations.ShapeBucketSlotDate {
			continue
		}
		if out[i].Class == integrations.ShapeBucketSlotUUID && appMade.hasField(out[i].FieldName) {
			out[i].Class = integrations.ShapeBucketSlotUnsafe
			out[i].Value = ""
			continue
		}
		v := strings.TrimSpace(out[i].Value)
		if v == "" {
			continue
		}
		sum := sha256.Sum256([]byte(v))
		sum[6] = (sum[6] & 0x0f) | 0x40
		sum[8] = (sum[8] & 0x3f) | 0x80
		var ubuf [36]byte
		hex.Encode(ubuf[0:8], sum[0:4])
		ubuf[8] = '-'
		hex.Encode(ubuf[9:13], sum[4:6])
		ubuf[13] = '-'
		hex.Encode(ubuf[14:18], sum[6:8])
		ubuf[18] = '-'
		hex.Encode(ubuf[19:23], sum[8:10])
		ubuf[23] = '-'
		hex.Encode(ubuf[24:36], sum[10:16])
		out[i].Class = integrations.ShapeBucketSlotUUID
		out[i].Value = string(ubuf[:])
	}
	return out
}

func getOrBuildGenericTDSHookedShapeBucketIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	hookLive GenericShapeBucketLive,
	appMade *genericShapeAppMadeInfo,
	fallbackPool []*models.Mock,
) (*integrations.ShapeBucketIndex, bool) {
	if db == nil || hookLive.ShapeKey == "" || genericShapeBucketEntryDisabled(db) {
		return nil, false
	}
	rootDb := unwrapGenericBaseDB(db)
	if rootDb == nil {
		rootDb = db
	}
	recGen, okRec := integrations.RecordedSetGenOf(db)
	if !okRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return nil, false
	}
	_, hasAllSet := rootDb.(integrations.AllRecordedSetRanger)
	_, hasRecSet := rootDb.(integrations.RecordedSetRanger)
	useRecordedSet := hasAllSet || hasRecSet
	if !useRecordedSet && len(fallbackPool) == 0 {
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
			memoShape, memoExt, memoParsed = extractGenericTDSHookedShapeBucketMockWithShape(m)
			if memoParsed && !memoExt.Undecided && len(memoExt.Slots) > 0 {
				memoExt.Slots = canonicalizeTDSHookedSlots(memoExt.Slots, appMade)
			}
		}
		return memoShape, memoExt, memoParsed
	}
	viewTag := "whole:tdshook"
	if appMade != nil && len(appMade.fields) > 0 {
		viewTag += ":am"
	}
	cfg := integrations.ShapeBucketConfig{
		Kind:           models.GENERIC,
		SubKind:        genericShapeBucketSubKind,
		IsWrite:        false,
		UUIDSafeInView: true,
		Shape:          hookLive.ShapeKey,
		ViewTag:        viewTag,
		Stream: func(sctx context.Context, visit func(*models.Mock) bool) error {
			if useRecordedSet {
				count := 0
				var loadErr error
				cb := func(_ string, load func() (*models.Mock, error)) bool {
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
				}
				var rerr error
				if hasAllSet {
					_, rerr = integrations.RangeAllRecordedSet(rootDb, cb)
				} else {
					_, rerr = integrations.RangeRecordedSet(rootDb, models.GENERIC, cb)
				}
				if loadErr != nil {
					return loadErr
				}
				if rerr == nil && count > 0 {
					return nil
				}
			}
			for i, m := range fallbackPool {
				if i&255 == 0 && sctx != nil && sctx.Err() != nil {
					return sctx.Err()
				}
				if m == nil || m.Kind != models.GENERIC {
					continue
				}
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		IsHidden: func(m *models.Mock) bool {
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 || !genericMockHasRequestMask(m) {
				return true
			}
			if isTDSNonQueryProtocolMock(m) {
				return true
			}
			sh, ext, parsed := evalMemo(m)
			return !parsed || ext.Undecided || sh != hookLive.ShapeKey
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			_, ext, _ := evalMemo(m)
			return ext
		},
	}
	return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, useRecordedSet, cfg)
}

func tryGenericTDSHookedShapeBucketRead(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	live GenericShapeBucketLive,
	qOpts integrations.ShapeBucketQueryOpts,
	allMocks []*models.Mock,
	refused map[any]struct{},
	baseOpts dynamicval.Options,
	appMade *genericShapeAppMadeInfo,
	candEligible func(*models.Mock) bool,
	inOpenTest bool,
	allowLaterPause bool,
) *models.Mock {
	if !hasPayloadHook() || !live.IsTDS || live.IsWrite || len(liveRaw) < 8 || (liveRaw[0] != 0x01 && liveRaw[0] != 0x03) {
		return nil
	}
	hookRaw, okHook := applyGenericPayloadHook(liveRaw)
	if !okHook || len(hookRaw) == 0 || bytes.Equal(hookRaw, liveRaw) {
		return nil
	}
	hookLive, okHL := ExtractGenericShapeBucketLive(nil, hookRaw, nil, live.LoginHash)
	if !okHL || hookLive.ShapeKey == "" || hookLive.ShapeKey != live.ShapeKey {
		return nil
	}
	idxHook, okIdx := getOrBuildGenericTDSHookedShapeBucketIndex(ctx, mockDb, hookLive, appMade, allMocks)
	if !okIdx || idxHook == nil || idxHook.NumRecs == 0 {
		return nil
	}
	qSlots := canonicalizeTDSHookedSlots(hookLive.Slots, appMade)
	res := idxHook.Query(qSlots, qOpts)
	if res.UseSlowPath || res.NeverRecorded || len(res.Candidates) == 0 {
		return nil
	}
	sentReq := newSentRequest(reqBuff)
	var byName map[string]int
	var poolCache *outsideRuleAPoolMetaCache
	liveHasDate := genericLiveHasDateSlot(live.Slots)
	var liveFilterSlots []outsideReadFilterSlot
	if inOpenTest {
		liveFilterSlots = extractOutsideReadFilterSlots(liveRaw)
	}
	tierCands := genericPartitionCandsByPauseTier(mockDb, idxHook, res.Candidates, allowLaterPause)
	var pollEligible []*models.Mock
	for tierIdx, tier := range tierCands {
		if len(tier) == 0 {
			continue
		}
		var diskByName map[string]*models.Mock
		if allowLaterPause {
			diskByName = genericResolveMissingCandsByName(ctx, mockDb, allMocks, &byName, idxHook, tier)
		}
		for _, ri := range tier {
			name := idxHook.RecName(ri)
			var cand *models.Mock
			if pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, name); pos >= 0 {
				cand = allMocks[pos]
			} else if diskByName != nil {
				cand = diskByName[name]
			}
			if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
				continue
			}
			if candEligible != nil && !candEligible(cand) {
				continue
			}
			if inOpenTest {
				if outsideMockOwnedByTest(mockDb, cand) || (!integrations.InBackground(mockDb, cand.Name) && !genericOutsideMockBelongsToNoTest(mockDb, cand)) {
					continue
				}
			}
			if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
				continue
			}
			recRaw, okR := mockRecordedRawBounded(cand)
			if !okR || !tdsHookedFieldsMatchRecorded(recRaw, liveRaw, hookRaw) {
				continue
			}
			candOpts := baseOpts
			candOpts.RecordedAt = cand.Spec.ReqTimestampMock
			if candOpts.AppZone == nil {
				candOpts.AppZone = qOpts.AppZone
			}
			if inOpenTest {
				if okOpen, _ := openTestTDSOutsideReadAllowedWithHook(mockDb, cand, sentReq, liveRaw, liveFilterSlots, allMocks, &poolCache, candOpts, true, hookRaw, true); !okOpen {
					continue
				}
			} else if !outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true, false, true, hookRaw, true) {
				continue
			}
			if !genericFinalMayServe(mockDb, cand, reqBuff, allMocks) {
				continue
			}
			if idxHook.AllAnswersEqual || tierIdx == 2 {
				return cand
			}
			pollEligible = append(pollEligible, cand)
		}
		if len(pollEligible) > 0 {
			break
		}
	}
	if len(pollEligible) > 0 {
		if won, _ := pickGenericPollReadCandidate(mockDb, pollEligible, nil); won != nil {
			return won
		}
	}
	return nil
}

// isTDSNonQueryProtocolMock reports whether m's recorded request is a TDS
// protocol-phase / non-query packet (PRELOGIN 0x12, LOGIN7 0x10, SSPI 0x11,
// ATTENTION 0x06, TM 0x0e, etc.) that cannot match a TDS SQL Batch (0x01) or
// RPC Request (0x03) query.
func isTDSNonQueryProtocolMock(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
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

func genericStructuralStagingGen(db integrations.MockMemDb) uint64 {
	if db == nil {
		return 0
	}
	if r, ok := db.(integrations.StructuralStagingGenerationReader); ok {
		return r.StructuralStagingGeneration()
	}
	if root := unwrapGenericBaseDB(db); root != nil {
		if r, ok := root.(integrations.StructuralStagingGenerationReader); ok {
			return r.StructuralStagingGeneration()
		}
	}
	if ep, ok := integrations.StagingEpochOf(db); ok {
		return ep
	}
	return 0
}

type sharedPoolNameCall struct {
	done chan struct{}
	m    map[string]int
}

func (s *genericDynamicEchoState) getOrBuildPoolNameMap(
	db integrations.MockMemDb,
	echoEpoch uint64,
	pool []*models.Mock,
) map[string]int {
	if s == nil || db == nil || len(pool) < 64 {
		return nil
	}
	structGen := genericStructuralStagingGen(db)
	n, first, mid, last := sliceEdges(pool)
	key := sharedRuleAPoolMetaKey{
		epoch:    echoEpoch,
		stageGen: structGen,
		n:        n,
		first:    first,
		mid:      mid,
		last:     last,
	}
	s.poolNameMu.Lock()
	if s.poolNameCache != nil {
		if m, hit := s.poolNameCache[key]; hit {
			s.poolNameMu.Unlock()
			return m
		}
	}
	if s.poolNameInFlight != nil {
		if call, running := s.poolNameInFlight[key]; running {
			s.poolNameMu.Unlock()
			<-call.done
			return call.m
		}
	}
	call := &sharedPoolNameCall{done: make(chan struct{})}
	if s.poolNameInFlight == nil {
		s.poolNameInFlight = make(map[sharedRuleAPoolMetaKey]*sharedPoolNameCall)
	}
	s.poolNameInFlight[key] = call
	s.poolNameMu.Unlock()

	var m map[string]int
	defer func() {
		s.mu.Lock()
		sameEpoch := s.epoch == echoEpoch
		s.mu.Unlock()
		s.poolNameMu.Lock()
		call.m = m
		if m != nil && sameEpoch {
			if s.poolNameCache == nil {
				s.poolNameCache = make(map[sharedRuleAPoolMetaKey]map[string]int, 4)
			}
			if _, exists := s.poolNameCache[key]; !exists {
				if len(s.poolNameOrder) >= 4 {
					evict := s.poolNameOrder[0]
					s.poolNameOrder = s.poolNameOrder[1:]
					delete(s.poolNameCache, evict)
				}
				s.poolNameOrder = append(s.poolNameOrder, key)
			}
			s.poolNameCache[key] = m
		}
		delete(s.poolNameInFlight, key)
		close(call.done)
		s.poolNameMu.Unlock()
	}()

	m = make(map[string]int, len(pool))
	for i, mk := range pool {
		if mk != nil && mk.Name != "" {
			if _, exists := m[mk.Name]; !exists {
				m[mk.Name] = i
			}
		}
	}
	return m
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
	if hasPayloadHook() && live.IsTDS {
		if _, _, okHook := livePrep.getHookedTDS(); okHook {
			return false, nil, false, nil
		}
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
	// Noise-marked writes are hidden from the unmarked ShapeBucketIndex and
	// checked once per call via tryMarkedWrite (same rule as reads).
	markedWrites := getOrBuildGenericMarkedReadList(ctx, mockDb, live.ShapeKey, pool)
	hasSpentMarked := false
	if len(spentBg) > 0 {
		if sm := collectGenericMarkedEntriesForShape(spentBg, live.ShapeKey); len(sm) > 0 {
			hasSpentMarked = true
			markedWrites = append(markedWrites, sm...)
		}
	}
	markedWriteUnusedChecked := false
	markedWriteReuseChecked := false
	sentReqEarly := newSentRequest(reqBuff)
	enforceBareEarly := !isGenericOutsideBrokerProtocolWrite(liveRaw) &&
		!isGenericOutsideHandshakeOrLogin(liveRaw)
	tryMarkedWrite := func(allowReuse bool) (*models.Mock, []genericDynamicBinding) {
		if len(markedWrites) == 0 {
			return nil, nil
		}
		if allowReuse {
			if markedWriteReuseChecked {
				return nil, nil
			}
			markedWriteReuseChecked = true
		} else {
			if markedWriteUnusedChecked {
				return nil, nil
			}
			markedWriteUnusedChecked = true
		}
		return matchGenericMarkedWrites(
			ctx, mockDb, reqBuff, liveRaw, livePrep, sentReqEarly, live,
			markedWrites, pool, hasSpentMarked, inOpenTest, atAppStart, enforceBareEarly, allowReuse,
			echo, echoEpoch, scopeKey, hasScope, baseOpts, refused,
			eligible, isGloballySpent,
		)
	}
	refuseOrMarkedWrite := func() (bool, *models.Mock, bool, []genericDynamicBinding) {
		if wonM, bindsM := tryMarkedWrite(true); wonM != nil {
			return true, wonM, false, bindsM
		}
		return true, nil, true, nil
	}
	if live.IsTDS && live.IsWrite && !atAppStart {
		if handledW, wonW, bindsW := tryGenericTDSRecordedWriteByOwnID(
			ctx, mockDb, liveRaw, livePrep, live, pool,
			echo, echoEpoch, scopeKey, hasScope, baseOpts, refused, isGloballySpent,
		); handledW {
			return true, wonW, false, bindsW
		}
	}
	tag := "ow:" + scopeTag + ":" + extraTag
	viewTag := formatGenericShapeBucketViewTag(tag, false, pool, spentBg)
	idx, okIdx := getOrBuildGenericShapeBucketIndexMode(ctx, mockDb, viewTag, live, false, nil, pool, spentBg)
	if !okIdx {
		return false, nil, false, nil
	}
	// when a data-bearing write carries IDs/dates/epochs only
	// inside a digested JSON list, treat the bucket digest as undecided so
	// matchOutsideChangedWritePool compares the full body across candidates
	// (serving the exact recorded ID #150 instead of #0 and refusing unknown
	// echoed IDs) while keeping O(1) bare-receipt list writes intact.
	if idx.AllAnswersHaveData && genericLiveHasDroppedListDynamic(live.Slots) {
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
	if !atAppStart && idx.AllAnswersHaveData && idx.AllEchoID && !genericLiveHasDateSlot(live.Slots) {
		qOptsAll.RefuseUnknownUUID = true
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
		if wonM, bindsM := tryMarkedWrite(true); wonM != nil {
			return true, wonM, false, bindsM
		}
		if idx.NumRecs == 0 || (atAppStart && !idx.AllAnswersHaveData && !isGenericOrTDSLockShape(liveRaw)) {
			if idx.NumRecs == 0 && len(markedWrites) > 0 && !atAppStart {
				return true, nil, true, nil
			}
			return false, nil, false, nil
		}
		return true, nil, true, nil
	}
	// In an open test, DecideInOpenTestOutsideChangedCall refuses any outside
	// data-bearing write shape (>= 2 recordings with differing answers, or once
	// the open test has already answered its own writes of this shape) arriving
	// with a brand-new app-made UUID. Match that exact verdict on the fast path
	// so fast-path ON and OFF are identical under concurrent and sequential load.
	if inOpenTest && idx.AllAnswersHaveData && idx.NumRecs >= 2 &&
		genericLiveHasUUIDSlot(live.Slots) && !liveReadHasKnownRecordedUUID(live.Slots, baseOpts) &&
		(!idx.AllAnswersEqual || genericOpenTestAnsweredOwnShape(mockDb, live.ShapeKey)) {
		if wonM, bindsM := tryMarkedWrite(true); wonM != nil {
			return true, wonM, false, bindsM
		}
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
			// F2: before wrapping to other pauses on a bare-receipt write,
			// try ONLY unused marked rows so a spent marked row never beats
			// an unused unmarked row in another pause.
			if wonM, bindsM := tryMarkedWrite(idx.AllAnswersHaveData); wonM != nil {
				return true, wonM, false, bindsM
			}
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
						return refuseOrMarkedWrite()
					}
				}
			}
		}
	}

	var poolByName map[string]int
	if echo != nil && len(pool) >= 64 {
		poolByName = echo.getOrBuildPoolNameMap(mockDb, echoEpoch, pool)
	}
	resolveWriteMock := func(recIdx uint32, name string) *models.Mock {
		if int(recIdx) < len(pool) && pool[recIdx] != nil && pool[recIdx].Name == name {
			return pool[recIdx]
		}
		if poolByName != nil {
			if pos, ok := poolByName[name]; ok && pos < len(pool) {
				return pool[pos]
			}
		} else {
			if pos := resolveGenericPoolIdxByName(pool, &poolByName, recIdx, name); pos >= 0 {
				return pool[pos]
			}
		}
		for _, sm := range spentBg {
			if sm != nil && sm.Name == name {
				return sm
			}
		}
		return nil
	}
	enforceBareReceiptAdmit := !isGenericOutsideBrokerProtocolWrite(liveRaw) &&
		!isGenericOutsideHandshakeOrLogin(liveRaw)
	isLockShape := isGenericOrTDSLockShape(liveRaw)
	sentReq := newSentRequest(reqBuff)
	var pauseRule5 *integrations.LearnedMarkRule5Lookup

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
				cand := resolveWriteMock(ri, idx.RecName(ri))
				if cand == nil {
					allBadDate = false
					break
				}
				if !genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
					allBadDate = false
					break
				}
			}
			if allBadDate {
				return refuseOrMarkedWrite()
			}
		}
		if !bigShape && idx.AllAnswersHaveData {
			return false, nil, false, nil
		}
		// Judge the indexed small-bucket candidates (for big shapes and for
		// small bare-receipt lock/heartbeat shapes so <= 256 and > 256 behave
		// identically).
		trySmallBucket := func(cands []uint32, reuseBareReceipt bool) (*models.Mock, []genericDynamicBinding, bool, bool) {
			sawRefuse := false
			for _, ri := range cands {
				if ctx != nil && ctx.Err() != nil {
					return nil, nil, false, true
				}
				cand := resolveWriteMock(ri, idx.RecName(ri))
				if cand == nil {
					continue
				}
				if cand == nil || isRefusedMock(refused, cand) || (!reuseBareReceipt && isGloballySpent(cand)) || !eligible(cand) {
					continue
				}
				if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
					sawRefuse = true
					continue
				}
				var candNoise *util.NoiseChecker
				if genericMockHasRequestMask(cand) && len(cand.Noise) > 0 {
					if !atAppStart && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
						continue
					}
					if echo != nil {
						candNoise = echo.getNoiseChecker(cand.Noise)
					} else {
						candNoise = util.NewNoiseChecker(cand.Noise)
					}
					if sentReq.isRecorded(cand.Spec.GenericRequests, candNoise, false) {
						if ctx != nil && ctx.Err() != nil {
							return nil, nil, false, true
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
						return cand, nil, false, false
					}
				}
				recPrep := echo.getOrPrepareCandidate(cand, echoEpoch)
				if recPrep == nil {
					continue
				}
				noteGenericCandidateVisitForTest()
				opts := baseOpts
				opts.RecordedAt = cand.Spec.ReqTimestampMock
				work := 0
				mres := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, candNoise, nil, &work)
				if mres.aborted {
					return nil, nil, false, true
				}
				if mres.verdict.refusedTDSWhereKey {
					sawRefuse = true
					continue
				}
				candIsBareReceipt := !idx.AllAnswersHaveData && genericMockIsBareReceipt(cand)
				applyGenericPauseOrderNumberAdmit(
					ctx, mockDb, cand, recPrep, livePrep, liveRaw, pool, opts,
					echo, scopeKey, hasScope, candNoise, nil, &work,
					inOpenTest, atAppStart, liveHasDate, candIsBareReceipt, &pauseRule5, &mres,
				)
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
					return nil, nil, false, true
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
				return cand, mres.bindings, false, false
			}
			return nil, nil, sawRefuse, false
		}
		if cand, binds, sawRef, aborted := trySmallBucket(res.Candidates, false); aborted {
			return true, nil, true, nil
		} else if cand != nil {
			return true, cand, false, binds
		} else if !idx.AllAnswersHaveData {
			// Pause-exhausted wrap & bare-receipt reuse (same verdict for <= 256
			// and > 256 sets): when present pause is exhausted on a bare-receipt
			// write, try resAll unused first, then repeatable bare-receipt reuse.
			if presentOnly && resAll.GiantBucket {
				qOpts = qOptsAll
				res = resAll
			} else if presentOnly && len(resAll.Candidates) > 0 {
				if cand2, binds2, _, aborted2 := trySmallBucket(resAll.Candidates, false); aborted2 {
					return true, nil, true, nil
				} else if cand2 != nil {
					return true, cand2, false, binds2
				}
				if cand3, binds3, _, aborted3 := trySmallBucket(resAll.Candidates, true); aborted3 {
					return true, nil, true, nil
				} else if cand3 != nil {
					return true, cand3, false, binds3
				}
				if bigShape || sawRef {
					return refuseOrMarkedWrite()
				}
				return false, nil, false, nil
			} else if len(resAll.Candidates) > 0 {
				if cand3, binds3, _, aborted3 := trySmallBucket(resAll.Candidates, true); aborted3 {
					return true, nil, true, nil
				} else if cand3 != nil {
					return true, cand3, false, binds3
				}
				if bigShape || sawRef {
					return refuseOrMarkedWrite()
				}
				return false, nil, false, nil
			} else {
				if bigShape || sawRef {
					return refuseOrMarkedWrite()
				}
				return false, nil, false, nil
			}
		} else {
			return refuseOrMarkedWrite()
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
					cand := resolveWriteMock(ri, idxEx.RecName(ri))
					if cand == nil {
						continue
					}
					if cand == nil || isRefusedMock(refused, cand) || isGloballySpent(cand) || !eligible(cand) {
						continue
					}
					var candNoise *util.NoiseChecker
					if genericMockHasRequestMask(cand) && len(cand.Noise) > 0 {
						if !atAppStart && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
							continue
						}
						if echo != nil {
							candNoise = echo.getNoiseChecker(cand.Noise)
						} else {
							candNoise = util.NewNoiseChecker(cand.Noise)
						}
						if sentReq.isRecorded(cand.Spec.GenericRequests, candNoise, false) {
							sc := genericShapeBucketStoreClaimOf(ctx)
							if sc != nil && sc.claim != nil {
								if !sc.claim(cand) {
									continue
								}
								sc.claimed = cand
							}
							return true, cand, false, nil
						}
					}
					recPrep := echo.getOrPrepareCandidate(cand, echoEpoch)
					if recPrep == nil {
						continue
					}
					noteGenericCandidateVisitForTest()
					opts := baseOpts
					opts.RecordedAt = cand.Spec.ReqTimestampMock
					work := 0
					mres := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, candNoise, nil, &work)
					if mres.aborted {
						return true, nil, true, nil
					}
					candIsBareReceipt := !idxEx.AllAnswersHaveData && genericMockIsBareReceipt(cand)
					applyGenericPauseOrderNumberAdmit(
						ctx, mockDb, cand, recPrep, livePrep, liveRaw, pool, opts,
						echo, scopeKey, hasScope, candNoise, nil, &work,
						inOpenTest, atAppStart, liveHasDate, candIsBareReceipt, &pauseRule5, &mres,
					)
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
	// (e.g. a never-recorded 12-hex ID on MS-TDS INSERT... OUTPUT or a wrong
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
					live.Slots[p].Class != integrations.ShapeBucketSlotUUID &&
					live.Slots[p].Class != integrations.ShapeBucketSlotUnsafe {
					absentIdx = append(absentIdx, p)
					repRecIdx = pres.RepresentativeRecIdx
					hasRep = true
				}
			}
		}
		if len(absentIdx) == 0 && !baseOpts.IndexIncomplete && baseOpts.IsKnownRecordedValue != nil && idx.NumRecs > 0 {
			for p, sl := range live.Slots {
				if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotDate ||
					sl.Class == integrations.ShapeBucketSlotUUID ||
					sl.Class == integrations.ShapeBucketSlotUnsafe {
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
			repCand := resolveWriteMock(repRecIdx, idx.RecName(repRecIdx))
			if repCand != nil && !genericMockHasRequestMask(repCand) {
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
							if !inOpenTest && !atAppStart && !baseOpts.IndexIncomplete &&
								isGenericPauseOrderNumberDiff(repCand, liveRaw) &&
								!genericPauseBareReceiptRule5Refuses(mockDb, repCand, liveRaw, pool, &pauseRule5) {
								continue
							}
							if enforceBareReceiptAdmit || isLockShape {
								if !baseOpts.IndexIncomplete && !sameCrossZoneClock(qualField, recSl.Value, liveSl.Value, slotOpts) {
									return refuseOrMarkedWrite()
								}
							} else {
								continue
							}
						}
						verdict, _, _ := dynamicval.MatchFieldValueVerdict(qualField, recSl.Value, liveSl.Value, slotOpts)
						if verdict == dynamicval.VerdictDifferent {
							return refuseOrMarkedWrite()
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

	spentReader, hasSpentReader := mockDb.(interface{ MockSpent(string) bool })
	isNameSpent := func(name string) bool {
		if name == "" {
			return false
		}
		if hasSpentReader && spentReader.MockSpent(name) {
			return true
		}
		if echo != nil && echo.isOutsideWriteClaimed(claimEpoch, "name:"+name) {
			return true
		}
		if cache != nil && (cache.isDeleted(name) || cache.isUsed(name)) {
			return true
		}
		return integrations.OutsideUsedBetween(mockDb, name) || integrations.IsOutsidePoolUsed(mockDb, name)
	}
	var scanAborted bool
	makeTryClaim := func(reuseBareReceipt bool) func(recIdx uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
		return func(recIdx uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
			cand := resolveWriteMock(recIdx, name)
			if cand == nil {
				if !reuseBareReceipt && hasSpentReader && spentReader.MockSpent(name) {
					return integrations.ShapeBucketClaimAlreadySpent, nil
				}
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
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
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			var candNoise *util.NoiseChecker
			if genericMockHasRequestMask(cand) && len(cand.Noise) > 0 {
				if !atAppStart && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if echo != nil {
					candNoise = echo.getNoiseChecker(cand.Noise)
				} else {
					candNoise = util.NewNoiseChecker(cand.Noise)
				}
				if sentReq.isRecorded(cand.Spec.GenericRequests, candNoise, false) {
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
							wonBindings = nil
							return integrations.ShapeBucketClaimWon, nil
						}
					} else if sc := genericShapeBucketStoreClaimOf(ctx); sc != nil {
						sc.claimed = cand
					}
					wonMock = cand
					wonBindings = nil
					return integrations.ShapeBucketClaimWonKeepUnspent, nil
				}
			}
			recPrep := echo.getOrPrepareCandidate(cand, echoEpoch)
			if recPrep == nil {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			noteGenericCandidateVisitForTest()
			opts := baseOpts
			opts.RecordedAt = cand.Spec.ReqTimestampMock
			work := 0
			mres := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, candNoise, nil, &work)
			if mres.aborted {
				scanAborted = true
				return integrations.ShapeBucketClaimStop, nil
			}
			if mres.verdict.refusedTDSWhereKey {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			candIsBareReceipt := !idx.AllAnswersHaveData && genericMockIsBareReceipt(cand)
			applyGenericPauseOrderNumberAdmit(
				ctx, mockDb, cand, recPrep, livePrep, liveRaw, pool, opts,
				echo, scopeKey, hasScope, candNoise, nil, &work,
				inOpenTest, atAppStart, liveHasDate, candIsBareReceipt, &pauseRule5, &mres,
			)
			if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, cand, mres) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			fits := mres.matched && !mres.opaqueBinaryDiff && mres.unclearReason != "binary_frame_diff" && mres.unclearReason != "token_count_unclear"
			if !fits && !enforceBareReceiptAdmit && inOpenTest && !idx.AllAnswersHaveData &&
				!mres.verdict.refusedTDSWhereKey && !mres.opaqueBinaryDiff &&
				genericReleasedWouldAnswer(cand, reqBuff) {
				fits = true
			}
			if !fits {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if mres.usedUnnamedPlainNumber && (idx.AllAnswersHaveData || !genericReleasedWouldAnswer(cand, reqBuff)) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if reuseBareReceipt && !isLockShape && !genericReleasedWouldAnswer(cand, reqBuff) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if ctx != nil && ctx.Err() != nil {
				return integrations.ShapeBucketClaimStop, ctx.Err()
			}
			if !genericFinalMayServe(mockDb, cand, reqBuff, nil) {
				return integrations.ShapeBucketClaimSkipCaller, nil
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
	if scanAborted || (ctx != nil && ctx.Err() != nil) {
		return true, nil, true, nil
	}
	// Rule 13(4): WindowEnded is NEVER a refusal; hand off to
	// matchOutsideChangedWritePool so the shared scan or batched fallback
	// checks the full cohort once for all callers.
	if !claimRes.Won && err == nil &&
		claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded {
		return false, nil, false, nil
	}
	if !claimRes.Won && err == nil &&
		claimRes.Outcome != integrations.ShapeBucketClaimOutcomeNotUsable &&
		presentOnly && !idx.AllAnswersHaveData {
		// Pause-exhausted wrap (same verdict for <= 256 and > 256 sets): when
		// the present pause is exhausted on a bare-receipt write, continue from
		// the front in recorded order.
		claimRes, err = idx.ClaimNextOrderedDetailed(ctx, resAll.BucketSig, live.Slots, qOptsAll, claimOpts, isNameSpent, makeTryClaim(false))
		if scanAborted || (ctx != nil && ctx.Err() != nil) {
			return true, nil, true, nil
		}
		if !claimRes.Won && err == nil &&
			claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded {
			return false, nil, false, nil
		}
	}
	if !claimRes.Won && err == nil && !idx.AllAnswersHaveData &&
		(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
			claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNoCandidates ||
			claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll ||
			claimRes.Outcome == integrations.ShapeBucketClaimOutcomeBusy) {
		// Bare-receipt writes (heartbeats, lock renewals) reuse fitting
		// recordings once all unused recordings in the current view are spent.
		reuseOpts := integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}
		claimRes, err = idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, live.Slots, qOpts, reuseOpts, nil, makeTryClaim(true))
		if scanAborted || (ctx != nil && ctx.Err() != nil) {
			return true, nil, true, nil
		}
		if !claimRes.Won && err == nil && presentOnly &&
			claimRes.Outcome != integrations.ShapeBucketClaimOutcomeWindowEnded {
			claimRes, err = idx.ClaimNextOrderedDetailed(ctx, resAll.BucketSig, live.Slots, qOptsAll, reuseOpts, nil, makeTryClaim(true))
			if scanAborted || (ctx != nil && ctx.Err() != nil) {
				return true, nil, true, nil
			}
		}
	}
	if scanAborted || (ctx != nil && ctx.Err() != nil) {
		return true, nil, true, nil
	}
	if claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNotUsable ||
		claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded ||
		claimRes.Outcome == integrations.ShapeBucketClaimOutcomeBusy {
		return false, nil, false, nil
	}
	if err != nil {
		return true, nil, true, nil
	}
	if !claimRes.Won || wonMock == nil {
		if wonM, bindsM := tryMarkedWrite(true); wonM != nil {
			return true, wonM, false, bindsM
		}
		if bigShape {
			return true, nil, true, nil
		}
		return false, nil, false, nil
	}
	return true, wonMock, false, wonBindings
}

func genericLiveHasDroppedListDynamic(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if strings.HasSuffix(sl.FieldName, "[dyn]") {
			return true
		}
	}
	return false
}

// matchGenericMarkedWrites evaluates only the shape's noise-marked write
// recordings once per call (direct when <= 256, RunShapeBucketBatchedFallback
// when > 256), claiming the first fitting unused recording in recorded order.
func matchGenericMarkedWrites(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	livePrep *preparedGenericPayload,
	sentReq *sentRequest,
	live GenericShapeBucketLive,
	marked []sharedMarkedReadEntry,
	pool []*models.Mock,
	hasSpentMarked bool,
	inOpenTest bool,
	atAppStart bool,
	enforceBareReceiptAdmit bool,
	allowReuse bool,
	echo *genericDynamicEchoState,
	echoEpoch uint64,
	scopeKey genericDynamicScopeKey,
	hasScope bool,
	baseOpts dynamicval.Options,
	refused map[any]struct{},
	eligible func(*models.Mock) bool,
	isGloballySpent func(*models.Mock) bool,
) (*models.Mock, []genericDynamicBinding) {
	if len(marked) == 0 || (ctx != nil && ctx.Err() != nil) {
		return nil, nil
	}
	isLockShape := isGenericOrTDSLockShape(liveRaw)
	evalEntry := func(e sharedMarkedReadEntry, reuseBare bool) (*models.Mock, []genericDynamicBinding) {
		cand := e.mock
		if cand == nil || isRefusedMock(refused, cand) || (!reuseBare && isGloballySpent(cand)) || !eligible(cand) {
			return nil, nil
		}
		candIsBare := genericMockIsBareReceipt(cand)
		if reuseBare && (!candIsBare || (!isLockShape && !genericReleasedWouldAnswer(cand, reqBuff))) {
			return nil, nil
		}
		// Never borrow a noise-marked data-bearing echo write (e.g. wrote-<rec-uuid>)
		// for a never-recorded live UUID when unmarked recordings of the same shape
		// refuse unknown UUIDs (gap, or open test after its own writes were served).
		if !atAppStart && !candIsBare &&
			genericLiveHasUUIDSlot(live.Slots) && !liveReadHasKnownRecordedUUID(live.Slots, baseOpts) &&
			genericMarkedMockEchoesID(cand, genericCanonicalAnswerBytesForPause(cand)) &&
			(!inOpenTest || genericOpenTestAnsweredOwnShape(mockDb, live.ShapeKey)) {
			return nil, nil
		}
		if !atAppStart && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
			return nil, nil
		}
		var nc *util.NoiseChecker
		if len(cand.Noise) > 0 {
			if echo != nil {
				nc = echo.getNoiseChecker(cand.Noise)
			} else {
				nc = util.NewNoiseChecker(cand.Noise)
			}
		}
		if !atAppStart && (!candIsBare || nc == nil) {
			slots := e.slots
			if len(slots) == 0 {
				_, slots, _ = extractGenericMarkedReadShapeAndSlots(cand)
			}
			if len(slots) > 0 && len(slots) == len(live.Slots) {
				for si, lsl := range live.Slots {
					rsl := slots[si]
					if lsl.IsNullOrAbsent && rsl.IsNullOrAbsent {
						continue
					}
					rv := strings.TrimSpace(rsl.Value)
					lv := strings.TrimSpace(lsl.Value)
					if rv == lv {
						continue
					}
					if nc != nil && (nc.IsNoisy(rv) || nc.IsNoisyWithin(rv)) {
						continue
					}
					if lsl.Class == integrations.ShapeBucketSlotDate && rsl.Class == integrations.ShapeBucketSlotDate {
						continue
					}
					if isTDSWeekdayFieldName(lsl.FieldName) || (isSingleDigitWeekdayVal(rv) && isSingleDigitWeekdayVal(lv)) {
						continue
					}
					if nc == nil || rsl.Class != integrations.ShapeBucketSlotUnsafe {
						return nil, nil
					}
				}
			}
		}
		claimOrReuse := func() bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			sc := genericShapeBucketStoreClaimOf(ctx)
			if sc == nil {
				return true
			}
			if !reuseBare && sc.claim != nil {
				if !sc.claim(cand) {
					return false
				}
			}
			sc.claimed = cand
			return true
		}
		if nc != nil && sentReq.isRecorded(cand.Spec.GenericRequests, nc, false) {
			if !claimOrReuse() {
				return nil, nil
			}
			return cand, nil
		}
		recPrep := echo.getOrPrepareCandidate(cand, echoEpoch)
		if recPrep == nil {
			return nil, nil
		}
		noteGenericCandidateVisitForTest()
		opts := baseOpts
		opts.RecordedAt = cand.Spec.ReqTimestampMock
		work := 0
		mres := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, nc, nil, &work)
		if mres.aborted || mres.verdict.refusedTDSWhereKey {
			return nil, nil
		}
		var markedPauseRule5 *integrations.LearnedMarkRule5Lookup
		applyGenericPauseOrderNumberAdmit(
			ctx, mockDb, cand, recPrep, livePrep, liveRaw, pool, opts,
			echo, scopeKey, hasScope, nc, nil, &work,
			inOpenTest, atAppStart, genericLiveHasDateSlot(live.Slots), candIsBare, &markedPauseRule5, &mres,
		)
		if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBare, cand, mres) {
			return nil, nil
		}
		fits := mres.matched && !mres.opaqueBinaryDiff && mres.unclearReason != "binary_frame_diff" && mres.unclearReason != "token_count_unclear"
		if !fits {
			return nil, nil
		}
		if !claimOrReuse() {
			return nil, nil
		}
		return cand, mres.bindings
	}
	var entryByMock map[*models.Mock]sharedMarkedReadEntry
	var markedPool *sharedMarkedReadPool
	if !hasSpentMarked && echo != nil && len(pool) > 0 {
		if mp := echo.getOrBuildSharedMarkedReads(ctx, mockDb, echoEpoch, pool); mp != nil {
			markedPool = mp
		}
	}
	if markedPool != nil && len(marked) > genericShapeBucketBigShapeThreshold && len(live.Slots) > 0 && len(live.Slots) <= 64 {
		if sIdx := markedPool.byShapeIdx[live.ShapeKey]; sIdx != nil && !sIdx.allPureMasked {
			var narrowed []sharedMarkedReadEntry
			if genericLiveHasUUIDSlot(live.Slots) {
				narrowed = sIdx.lookupWriteNoUUID(marked, live.Slots)
			} else {
				narrowed = sIdx.lookup(marked, live.Slots)
			}
			if len(narrowed) == 0 {
				return nil, nil
			}
			if len(narrowed) < len(marked) {
				marked = narrowed
			}
		}
	}
	if len(marked) <= genericShapeBucketBigShapeThreshold {
		for _, e := range marked {
			if won, binds := evalEntry(e, false); won != nil {
				return won, binds
			}
		}
		if allowReuse {
			for i := len(marked) - 1; i >= 0; i-- {
				if won, binds := evalEntry(marked[i], true); won != nil {
					return won, binds
				}
			}
		}
		return nil, nil
	}
	if entryByMock == nil {
		entryByMock = make(map[*models.Mock]sharedMarkedReadEntry, len(marked))
		for _, e := range marked {
			if e.mock != nil {
				entryByMock[e.mock] = e
			}
		}
	}
	nowAt := baseOpts.Now
	if nowAt.IsZero() {
		nowAt = integrations.AppClockNow(mockDb, time.Now())
	}
	appZone := baseOpts.AppZone
	if appZone == nil {
		appZone = integrations.AppZoneOf(ctx)
	}
	var zeroKey [32]byte
	runBatched := func(tagPrefix string, reuseBare bool) (*models.Mock, []genericDynamicBinding) {
		var wonMock *models.Mock
		var wonBinds []genericDynamicBinding
		viewTag := tagPrefix + live.ShapeKey + "|" + strconv.Itoa(len(marked))
		stream := func(sCtx context.Context, visit func(m *models.Mock) bool) error {
			if reuseBare {
				for i := len(marked) - 1; i >= 0; i-- {
					if i&63 == 0 && sCtx != nil && sCtx.Err() != nil {
						return sCtx.Err()
					}
					if marked[i].mock != nil && !visit(marked[i].mock) {
						return nil
					}
				}
				return nil
			}
			for i, e := range marked {
				if i&63 == 0 && sCtx != nil && sCtx.Err() != nil {
					return sCtx.Err()
				}
				if e.mock != nil && !visit(e.mock) {
					return nil
				}
			}
			return nil
		}
		match := func(m *models.Mock) bool {
			if wonMock != nil {
				return true
			}
			if e, ok := entryByMock[m]; ok {
				if w, b := evalEntry(e, reuseBare); w != nil {
					wonMock = w
					wonBinds = b
					return true
				}
			}
			return false
		}
		if _, bErr := integrations.RunShapeBucketBatchedFallback(
			ctx, mockDb, models.GENERIC, tagPrefix+live.ShapeKey, viewTag, zeroKey, nowAt, appZone, nil, stream, match,
		); bErr != nil || (ctx != nil && ctx.Err() != nil) {
			return nil, nil
		}
		return wonMock, wonBinds
	}
	if won, binds := runBatched("mw:", false); won != nil {
		return won, binds
	}
	if !allowReuse {
		return nil, nil
	}
	return runBatched("mwr:", true)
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

type genericRecordedWeekdayShapeKey struct {
	shapeKey  string
	recSetGen uint64
	viewID    string
}

type genericRecordedWeekdayVals struct {
	bySlot     []map[string]struct{}
	incomplete bool
	aborted    bool
	done       chan struct{}
}

func getOrComputeGenericRecordedWeekdayVals(
	ctx context.Context,
	db integrations.MockMemDb,
	live GenericShapeBucketLive,
	fallbackLists ...[]*models.Mock,
) *genericRecordedWeekdayVals {
	if live.ShapeKey == "" || len(live.Slots) == 0 {
		return nil
	}
	var (
		echo      *genericDynamicEchoState
		echoEpoch uint64
		recGen    uint64
		cacheKey  genericRecordedWeekdayShapeKey
	)
	if db != nil {
		echo, echoEpoch, _, _ = getGenericDynamicEcho(db)
		if g, okG := integrations.RecordedSetGenOf(db); okG {
			recGen = g
		}
		if echo != nil {
			viewID, _ := outsideNonKeptViewIdentity(db)
			cacheKey = genericRecordedWeekdayShapeKey{shapeKey: live.ShapeKey, recSetGen: recGen, viewID: viewID}
			for retry := 0; retry < 2; retry++ {
				echo.mu.Lock()
				if echo.epoch == echoEpoch && echo.recordedWeekdayShapes != nil {
					if existing, ok := echo.recordedWeekdayShapes[cacheKey]; ok {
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
				entry := &genericRecordedWeekdayVals{
					bySlot: make([]map[string]struct{}, len(live.Slots)),
					done:   make(chan struct{}),
				}
				if echo.epoch == echoEpoch {
					if echo.recordedWeekdayShapes == nil {
						echo.recordedWeekdayShapes = make(map[genericRecordedWeekdayShapeKey]*genericRecordedWeekdayVals, 8)
					}
					if len(echo.recordedWeekdayShapes) < 256 {
						echo.recordedWeekdayShapes[cacheKey] = entry
					}
				}
				echo.mu.Unlock()
				completed := computeGenericRecordedWeekdayValsInto(ctx, db, live, entry, fallbackLists...)
				if !completed {
					entry.aborted = true
					echo.mu.Lock()
					if echo.epoch == echoEpoch && echo.recordedWeekdayShapes != nil && echo.recordedWeekdayShapes[cacheKey] == entry {
						delete(echo.recordedWeekdayShapes, cacheKey)
					}
					echo.mu.Unlock()
				}
				close(entry.done)
				return entry
			}
			return nil
		}
	}
	entry := &genericRecordedWeekdayVals{bySlot: make([]map[string]struct{}, len(live.Slots))}
	if !computeGenericRecordedWeekdayValsInto(ctx, db, live, entry, fallbackLists...) {
		return nil
	}
	return entry
}

func computeGenericRecordedWeekdayValsInto(
	ctx context.Context,
	db integrations.MockMemDb,
	live GenericShapeBucketLive,
	out *genericRecordedWeekdayVals,
	fallbackLists ...[]*models.Mock,
) bool {
	nSlots := len(live.Slots)
	weekdaySlot := make([]bool, nSlots)
	anyWD := false
	for p, sl := range live.Slots {
		if isTDSWeekdayFieldName(sl.FieldName) {
			weekdaySlot[p] = true
			anyWD = true
		}
	}
	if !anyWD {
		return true
	}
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
			out.incomplete = true
			return false
		}
		recDate, _, hasRecDate := genericSlotsFirstCalendarDate(ext.Slots)
		recZone := time.UTC
		if !hasRecDate && !m.Spec.ReqTimestampMock.IsZero() {
			recDate = m.Spec.ReqTimestampMock
			hasRecDate = true
		}
		for p := 0; p < nSlots; p++ {
			if !weekdaySlot[p] || ext.Slots[p].IsNullOrAbsent {
				continue
			}
			rv := strings.ToLower(strings.TrimSpace(ext.Slots[p].Value))
			if rv == "" {
				continue
			}
			// Only record unfitted (plain search) weekday values such as
			// "friday" recorded on Monday. A weekday that fitted its own
			// recorded date (e.g. "monday" on Monday) is date-derived and must
			// refuse stale replay ("monday" on Tuesday, weekstay-).
			if hasRecDate && tdsWeekdayPairFitsDates("", time.Time{}, rv, recDate, recZone) {
				continue
			}
			if out.bySlot[p] == nil {
				out.bySlot[p] = make(map[string]struct{}, 4)
			}
			if _, ok := out.bySlot[p][rv]; !ok {
				if len(out.bySlot[p]) >= 64 {
					out.incomplete = true
					return false
				}
				out.bySlot[p][rv] = struct{}{}
			}
		}
		return true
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
			whole, rerr := integrations.RangeAllRecordedSetRequestsOnly(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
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
	return ctx == nil || ctx.Err() == nil
}

// genericLiveWeekdayImpossibleForDate reports whether live carries a named
// weekday slot whose value cannot match live's calendar date (or nowAt) under
// any weekday convention AND was never literally recorded at that slot for
// live's shape. when any recording of the shape carried that
// exact weekday string (e.g. "friday" recorded on Monday), it is an ordinary
// search value and is NOT refused here.
func genericLiveWeekdayImpossibleForDate(ctx context.Context, db integrations.MockMemDb, live GenericShapeBucketLive, nowAt time.Time, zone *time.Location, fallbackLists ...[]*models.Mock) bool {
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
	var badSlots []int
	for p, sl := range live.Slots {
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
			badSlots = append(badSlots, p)
		}
	}
	if len(badSlots) == 0 {
		return false
	}
	vals := getOrComputeGenericRecordedWeekdayVals(ctx, db, live, fallbackLists...)
	if vals == nil || vals.incomplete {
		return false
	}
	for _, p := range badSlots {
		lv := strings.ToLower(strings.TrimSpace(live.Slots[p].Value))
		if p >= len(vals.bySlot) {
			return true
		}
		if _, found := vals.bySlot[p][lv]; !found {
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
			whole, rerr := integrations.RangeAllRecordedSetRequestsOnly(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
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
	return genericRetryReadWithProvenWeekday(ctx, db, idx, res, live, qOpts, fallbackLists...)
}

// genericRetryReadWithProvenWeekday runs the bounded proven-weekday retry on
// an already-computed NeverRecorded index query result without re-running the
// initial exact lookup.
func genericRetryReadWithProvenWeekday(
	ctx context.Context,
	db integrations.MockMemDb,
	idx *integrations.ShapeBucketIndex,
	res integrations.ShapeBucketQueryResult,
	live GenericShapeBucketLive,
	qOpts integrations.ShapeBucketQueryOpts,
	fallbackLists ...[]*models.Mock,
) (integrations.ShapeBucketQueryResult, []integrations.ShapeBucketSlot, []bool) {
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
	for _, c := range shapeCands {
		if c != nil && genericMockHasRequestMask(c) {
			return false
		}
	}
	checked := 0
	for _, c := range shapeCands {
		if c == nil {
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
	if !ok || live.IsWrite || (genericBeforeFirstTest(db) && !genericLiveHasDateSlot(live.Slots)) || (live.IsTDS && !genericLiveHasDateOrUUID(live)) {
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
		// Verify no noise-marked recording for this shape fits before fast-refusing.
		echoSt, _, _, _ := getGenericDynamicEcho(db)
		for _, l := range lists {
			if marked := getOrBuildGenericMarkedReadList(ctx, db, live.ShapeKey, l); len(marked) > 0 {
				if len(marked) > genericShapeBucketBigShapeThreshold {
					return false
				}
				sentReq := newSentRequest(reqBuff)
				for _, e := range marked {
					if e.mock == nil || len(e.mock.Noise) == 0 {
						continue
					}
					var nc *util.NoiseChecker
					if echoSt != nil {
						nc = echoSt.getNoiseChecker(e.mock.Noise)
					} else {
						nc = util.NewNoiseChecker(e.mock.Noise)
					}
					if nc != nil && (sentReq.isRecorded(e.mock.Spec.GenericRequests, nc, false) ||
						sentReq.isRecordedMasked(e.mock.Spec.GenericRequests, nc)) {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

// tryGenericShapeBucketWriteCanFastRefuse is the write counterpart to
// tryGenericShapeBucketReadCanFastRefuse for Rule A and Last-Door: when the
// unmarked write ShapeBucketIndex proves NeverRecorded (e.g. an unknown-UUID
// write against an AllAnswersHaveData + AllEchoID shape or a never-recorded
// safe slot) and no noise-marked write for that shape matches, refuse O(1)
// without walking tens of thousands of mocks in findBinaryMatchFiltered.
func tryGenericShapeBucketWriteCanFastRefuse(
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
	if totalLen <= genericShapeBucketBigShapeThreshold || genericShapeBucketRAMTooSmall(db, totalLen) {
		return false
	}
	if genericBeforeFirstTest(db) {
		return false
	}
	live, ok := ExtractGenericShapeBucketLive(reqBuff, liveRaw, nil, genericLiveLoginHash(db))
	if !ok || !live.IsWrite {
		return false
	}
	if isGenericOutsideBrokerProtocolWrite(liveRaw) || isGenericOutsideHandshakeOrLogin(liveRaw) {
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
	if live.IsTDS && idx.AllAnswersHaveData {
		qOpts.RefuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
	}
	if idx.AllAnswersHaveData && idx.AllEchoID &&
		(!genericLiveHasDateSlot(live.Slots) || genericOpenTestAnsweredOwnShape(db, live.ShapeKey)) {
		qOpts.RefuseUnknownUUID = true
	}
	res := idx.Query(live.Slots, qOpts)
	noteGenericShapeBucketQuery(ctx, "write_fast_refuse_"+viewPrefix, live, res)
	if res.UseSlowPath || !res.NeverRecorded {
		return false
	}
	// Ensure no noise-marked write for this shape matches before fast-refusing.
	sentReq := newSentRequest(reqBuff)
	echoStW, _, _, _ := getGenericDynamicEcho(db)
	for _, l := range lists {
		marked := getOrBuildGenericMarkedReadList(ctx, db, live.ShapeKey, l)
		if len(marked) > genericShapeBucketBigShapeThreshold {
			return false
		}
		for _, e := range marked {
			if e.mock == nil || len(e.mock.Noise) == 0 {
				continue
			}
			var nc *util.NoiseChecker
			if echoStW != nil {
				nc = echoStW.getNoiseChecker(e.mock.Noise)
			} else {
				nc = util.NewNoiseChecker(e.mock.Noise)
			}
			if nc != nil && (sentReq.isRecorded(e.mock.Spec.GenericRequests, nc, false) ||
				sentReq.isRecordedMasked(e.mock.Spec.GenericRequests, nc)) {
				return false
			}
		}
	}
	return true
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

func genericNamedWeekdayCandidateMismatches(cand *models.Mock, recSlots, liveSlots []integrations.ShapeBucketSlot, p int) bool {
	if p < 0 || p >= len(recSlots) || p >= len(liveSlots) {
		return false
	}
	rv := strings.TrimSpace(recSlots[p].Value)
	lv := strings.TrimSpace(liveSlots[p].Value)
	if rv == "" || lv == "" {
		return false
	}
	recDate, _, okR := genericSlotsFirstCalendarDate(recSlots)
	if !okR && cand != nil && !cand.Spec.ReqTimestampMock.IsZero() {
		recDate = cand.Spec.ReqTimestampMock
		okR = true
	}
	liveDate, _, okL := genericSlotsFirstCalendarDate(liveSlots)
	if !okR || !okL {
		return false
	}
	recFitted := tdsWeekdayPairFitsDates("", time.Time{}, rv, recDate, time.UTC)
	liveFitted := tdsWeekdayPairFitsDates("", time.Time{}, lv, liveDate, time.UTC)
	if strings.EqualFold(rv, lv) {
		return recFitted && !liveFitted
	}
	return !tdsWeekdayPairFitsDates(rv, recDate, lv, liveDate, time.UTC)
}

func genericLiveHasDateSlot(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if sl.Class == integrations.ShapeBucketSlotDate && !sl.IsNullOrAbsent {
			return true
		}
	}
	return false
}

// genericReadCandidateSafeSlotsMatch verifies every non-date slot (and UUID
// slots when requireExactUUID is true) of cand against live so a hash
// collision, PosUnsafe bucket slot, or Undecided recording can never serve a
// differing non-masked value.
func genericPoolPredominantlyRequestMasked(pool []*models.Mock) bool {
	n := len(pool)
	if n < 2 {
		return false
	}
	if n <= 16 {
		hits := 0
		for _, m := range pool {
			if genericMockHasRequestMask(m) {
				hits++
			}
		}
		return hits*5 >= n*4
	}
	hits := 0
	for k := 1; k <= 5; k++ {
		if genericMockHasRequestMask(pool[(n*k)/6]) {
			hits++
		}
	}
	return hits >= 4
}

func genericExtractedHasSafeUUIDSlotWithAppMade(ext integrations.ShapeBucketExtracted, appMade *genericShapeAppMadeInfo) bool {
	for _, sl := range ext.Slots {
		if !sl.IsNullOrAbsent && sl.Class == integrations.ShapeBucketSlotUUID && !appMade.hasField(sl.FieldName) {
			return true
		}
	}
	return false
}

func genericExtractedHasClearSafeSlotWithAppMade(ext integrations.ShapeBucketExtracted, appMade *genericShapeAppMadeInfo) bool {
	for _, sl := range ext.Slots {
		if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUnsafe {
			continue
		}
		if appMade.hasField(sl.FieldName) {
			continue
		}
		if strings.TrimSpace(sl.Value) != "" {
			return true
		}
	}
	return false
}

func genericReadCandidateSafeSlotsMatch(mockDb integrations.MockMemDb, _ *integrations.ShapeBucketIndex, cand *models.Mock, live GenericShapeBucketLive, requireExactUUID bool, provenWeekday []bool) bool {
	return genericReadCandidateSafeSlotsMatchWithAppMade(mockDb, cand, live, requireExactUUID, provenWeekday, nil, nil)
}

func genericReadCandidateSafeSlotsMatchWithAppMade(_ integrations.MockMemDb, cand *models.Mock, live GenericShapeBucketLive, requireExactUUID bool, provenWeekday []bool, appMade *genericShapeAppMadeInfo, isKnownRec func(string) bool) bool {
	if cand == nil {
		return false
	}
	reqMasked := genericMockHasRequestMask(cand)
	ext := ExtractGenericShapeBucketMock(cand, live.ShapeKey)
	if ext.Undecided || len(ext.Slots) != len(live.Slots) || (reqMasked && !genericExtractedHasClearSafeSlotWithAppMade(ext, appMade)) {
		return false
	}
	equalClear := 0
	diffAppMade := 0
	for p, lsl := range live.Slots {
		rsl := ext.Slots[p]
		if lsl.Class == integrations.ShapeBucketSlotDate {
			if rsl.Class != integrations.ShapeBucketSlotDate {
				return false
			}
			continue
		}
		if lsl.Class == integrations.ShapeBucketSlotUnsafe || rsl.Class == integrations.ShapeBucketSlotUnsafe {
			if reqMasked && rsl.Class == integrations.ShapeBucketSlotUnsafe && rsl.Value == "" {
				continue
			}
			if lsl.Class == integrations.ShapeBucketSlotUnsafe && isTDSWeekdayFieldName(lsl.FieldName) {
				if genericNamedWeekdayCandidateMismatches(cand, ext.Slots, live.Slots, p) {
					return false
				}
				continue
			}
			if lsl.Class == integrations.ShapeBucketSlotUnsafe && (isGenericUnsafeFieldName(lsl.FieldName) || dynamicval.IsMeasuredEqualValue(lsl.FieldName, strings.TrimSpace(lsl.Value))) {
				v, k, _ := dynamicval.MatchFieldValueVerdict(lsl.FieldName, rsl.Value, lsl.Value, dynamicval.Options{})
				if k == dynamicval.KindMeasured && v != dynamicval.VerdictDifferent {
					continue
				}
			}
			if strings.TrimSpace(lsl.Value) == strings.TrimSpace(rsl.Value) && lsl.IsNullOrAbsent == rsl.IsNullOrAbsent {
				equalClear++
				continue
			}
			return false
		}
		if lsl.Class == integrations.ShapeBucketSlotPlain && p < len(provenWeekday) && provenWeekday[p] {
			recDate, _, okR := genericSlotsFirstCalendarDate(ext.Slots)
			liveDate, _, okL := genericSlotsFirstCalendarDate(live.Slots)
			if okR && okL && tdsWeekdayPairFitsDates(rsl.Value, recDate, lsl.Value, liveDate, time.UTC) {
				continue
			}
			return false
		}
		if lsl.Class == integrations.ShapeBucketSlotUUID && rsl.Class == integrations.ShapeBucketSlotUUID {
			lh, okL := integrations.CanonicalShapeBucketHash(lsl)
			rh, okR := integrations.CanonicalShapeBucketHash(rsl)
			if okL && okR && lh == rh {
				equalClear++
				continue
			}
			if !requireExactUUID {
				continue
			}
			if appMade.hasField(lsl.FieldName) &&
				(isKnownRec == nil || !isKnownRec(strings.TrimSpace(lsl.Value))) {
				diffAppMade++
				continue
			}
			return false
		}
		lh, okL := integrations.CanonicalShapeBucketHash(lsl)
		rh, okR := integrations.CanonicalShapeBucketHash(rsl)
		if !okL || !okR || lh != rh {
			return false
		}
		equalClear++
	}
	if reqMasked && equalClear == 0 {
		return false
	}
	return appMade.allowsCandidate(diffAppMade, equalClear)
}

// pickGenericPollReadCandidate applies the unified differing-answer read rule:
// when all matching recordings share one answer, return the first without
// consuming; when answers differ, claim and return the first unused recording
// in recorded order, and once all are served repeat the last matching
// recording.
func sameGenericPollReadRequests(a, b []models.Payload) bool {
	if sameRequests(a, b) {
		return true
	}
	rawA, okA := recordedPayloadsBytes(a, 64*1024)
	rawB, okB := recordedPayloadsBytes(b, 64*1024)
	if !okA || !okB {
		return false
	}
	normA, okNA := normalizeTDSForColdCache(rawA)
	normB, okNB := normalizeTDSForColdCache(rawB)
	if okNA && okNB && bytes.Equal(normA, normB) {
		return true
	}
	partsA, okPA := extractGenericBodyKeyParts(rawA)
	partsB, okPB := extractGenericBodyKeyParts(rawB)
	return okPA && okPB && partsA.primaryKey == partsB.primaryKey
}

func pickGenericPollReadCandidate(
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
	isUsed func(*models.Mock) bool,
) (chosen *models.Mock, newlyClaimed bool) {
	if len(cands) == 0 {
		return nil, false
	}
	if len(cands) == 1 {
		return cands[0], false
	}
	firstReq := cands[0].Spec.GenericRequests
	firstResp := cands[0].Spec.GenericResponses
	// Only treat recordings of the SAME recorded key/request as a multi-answer
	// poll; unrelated recordings that share an unsafe slot bucket keep #0.
	sameKeyCands := make([]*models.Mock, 0, len(cands))
	sameKeyCands = append(sameKeyCands, cands[0])
	answersDiffer := false
	for i := 1; i < len(cands); i++ {
		if !sameGenericPollReadRequests(firstReq, cands[i].Spec.GenericRequests) {
			continue
		}
		sameKeyCands = append(sameKeyCands, cands[i])
		if !sameGenericResponses(firstResp, cands[i].Spec.GenericResponses) {
			answersDiffer = true
		}
	}
	if !answersDiffer {
		return cands[0], false
	}
	// prefer recordings in the present pause first;
	// fall back to all same-key recordings when the present pause has none.
	if mockDb != nil && !integrations.MockReplaySession(mockDb) {
		if curP, schedP, hasP := integrations.CurrentPauseIndex(unwrapGenericRootDB(mockDb)); hasP && schedP != nil && curP > 0 {
			var curCands []*models.Mock
			for _, c := range sameKeyCands {
				if rp, placed := integrations.RecordingPauseIndex(schedP, c); placed && rp == curP {
					curCands = append(curCands, c)
				}
			}
			if len(curCands) > 0 {
				sameKeyCands = curCands
			}
		}
	}
	for _, c := range sameKeyCands {
		if isUsed != nil && isUsed(c) {
			continue
		}
		if isOutsideServedOnDB(mockDb, c) || integrations.IsRecordingUsed(mockDb, c) || integrations.IsOutsidePoolUsed(mockDb, c.Name) {
			continue
		}
		if tryClaimOutsideServedOnDB(mockDb, c) {
			return c, true
		}
	}
	return sameKeyCands[len(sameKeyCands)-1], false
}

// pickGenericExactBgReadFromSlice mirrors pickLiteralBgRead for the
// non-snapshot Door (c) fallback path.
func pickGenericExactBgReadFromSlice(
	mockDb integrations.MockMemDb,
	bgUnfiltered []*models.Mock,
	firstIdx int,
	reqBuff [][]byte,
	refused map[any]struct{},
	nowClock time.Time,
	mockReplay bool,
) (chosen *models.Mock, answersDiffer bool, newlyClaimed bool) {
	if firstIdx < 0 || firstIdx >= len(bgUnfiltered) {
		return nil, false, false
	}
	sentReq := newSentRequest(reqBuff)
	first := bgUnfiltered[firstIdx]
	if first == nil {
		return nil, false, false
	}
	var matching []*models.Mock
	for i := firstIdx; i < len(bgUnfiltered); i++ {
		m := bgUnfiltered[i]
		if m == nil || (refused != nil && isRefusedMock(refused, m)) {
			continue
		}
		if i != firstIdx && !sentReq.isRecorded(m.Spec.GenericRequests, nil, true) {
			continue
		}
		if !mockReplay && deferLiteralExactForClockShift(m, reqBuff, nowClock) {
			continue
		}
		matching = append(matching, m)
	}
	if len(matching) <= 1 {
		return first, false, false
	}
	diff := false
	for i := 1; i < len(matching); i++ {
		if !sameGenericResponses(matching[0].Spec.GenericResponses, matching[i].Spec.GenericResponses) {
			diff = true
			break
		}
	}
	if !diff {
		return matching[0], false, false
	}
	won, claimed := pickGenericPollReadCandidate(mockDb, matching, nil)
	return won, true, claimed
}

type genericPollBucketKey struct {
	viewID string
	sig    [32]byte
}

func makeGenericPollBucketKey(db integrations.MockMemDb, bucketSig [32]byte) genericPollBucketKey {
	id, _ := outsideNonKeptViewIdentity(db)
	return genericPollBucketKey{viewID: id, sig: bucketSig}
}

func (s *genericDynamicEchoState) setPollBucketLast(db integrations.MockMemDb, epoch uint64, bucketSig [32]byte, m *models.Mock) {
	if s == nil || m == nil || bucketSig == ([32]byte{}) {
		return
	}
	k := makeGenericPollBucketKey(db, bucketSig)
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return
	}
	if s.pollBucketLast == nil {
		s.pollBucketLast = make(map[genericPollBucketKey]*models.Mock, 8)
	}
	s.pollBucketLast[k] = m
}

func (s *genericDynamicEchoState) getPollBucketLast(db integrations.MockMemDb, epoch uint64, bucketSig [32]byte) *models.Mock {
	if s == nil || bucketSig == ([32]byte{}) {
		return nil
	}
	k := makeGenericPollBucketKey(db, bucketSig)
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return nil
	}
	return s.pollBucketLast[k]
}

func (s *genericDynamicEchoState) getPollBucketDiff(db integrations.MockMemDb, epoch uint64, bucketSig [32]byte) (diff bool, known bool) {
	if s == nil || bucketSig == ([32]byte{}) {
		return false, false
	}
	k := makeGenericPollBucketKey(db, bucketSig)
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return false, false
	}
	if s.pollBucketDiff == nil {
		return false, false
	}
	diff, known = s.pollBucketDiff[k]
	return diff, known
}

func (s *genericDynamicEchoState) setPollBucketDiff(db integrations.MockMemDb, epoch uint64, bucketSig [32]byte, diff bool) {
	if s == nil || bucketSig == ([32]byte{}) {
		return
	}
	k := makeGenericPollBucketKey(db, bucketSig)
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return
	}
	if s.pollBucketDiff == nil {
		s.pollBucketDiff = make(map[genericPollBucketKey]bool, 8)
	}
	s.pollBucketDiff[k] = diff
}

func (s *genericDynamicEchoState) isOwnedBucketEmpty(db integrations.MockMemDb, epoch uint64, bucketSig [32]byte) bool {
	if s == nil || bucketSig == ([32]byte{}) {
		return false
	}
	k := makeGenericPollBucketKey(db, bucketSig)
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return false
	}
	return s.ownedBucketEmpty != nil && s.ownedBucketEmpty[k]
}

func (s *genericDynamicEchoState) setOwnedBucketEmpty(db integrations.MockMemDb, epoch uint64, bucketSig [32]byte) {
	if s == nil || bucketSig == ([32]byte{}) {
		return
	}
	k := makeGenericPollBucketKey(db, bucketSig)
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return
	}
	if s.ownedBucketEmpty == nil {
		s.ownedBucketEmpty = make(map[genericPollBucketKey]bool, 4)
	}
	s.ownedBucketEmpty[k] = true
}

func (s *genericDynamicEchoState) isExactDiskOwnedEmpty(epoch uint64, key string) bool {
	if s == nil || key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return false
	}
	return s.exactDiskOwnedEmpty != nil && s.exactDiskOwnedEmpty[key]
}

func (s *genericDynamicEchoState) setExactDiskOwnedEmpty(epoch uint64, key string) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return
	}
	if s.exactDiskOwnedEmpty == nil {
		s.exactDiskOwnedEmpty = make(map[string]bool, 4)
	}
	s.exactDiskOwnedEmpty[key] = true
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
	liveHasDate := genericLiveHasDateSlot(live.Slots)
	if genericLiveWeekdayImpossibleForDate(ctx, mockDb, live, qOpts.Now, qOpts.AppZone, allMocks) {
		return nil, true, false
	}
	if liveHasDate && idx != nil {
		for p, sl := range querySlots {
			if idx.PosIsDate(p) {
				if pd := integrations.ParseShapeBucketDate(sl.Value, 0); pd.Kind == 1 || pd.Kind == 2 {
					if hits, complete := idx.ProbeDateDayRangeComplete(p, pd.DayEpoch-402, pd.DayEpoch+402); complete && len(hits) == 0 {
						return nil, true, false
					}
				}
			}
		}
	}
	sawRuleAFail := false
	sawOtherSkip := false
	var liveFilterSlots []outsideReadFilterSlot
	if checkBgMembership && live.IsTDS {
		liveFilterSlots = extractOutsideReadFilterSlots(liveRaw)
	}
	bucketDiff := false
	if !idx.AllAnswersEqual && requireExactUUID {
		echo, echoEp, _, _ := getGenericDynamicEcho(mockDb)
		known := false
		if echo != nil {
			bucketDiff, known = echo.getPollBucketDiff(mockDb, echoEp, res.BucketSig)
		}
		if !known {
			var firstReq []models.Payload
			var firstResp []models.Payload
			hasFirst := false
			probe := func(recIdx uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
				pos := resolveGenericPoolIdxByName(allMocks, &byName, recIdx, name)
				if pos < 0 {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				cand := allMocks[pos]
				if cand == nil || len(cand.Spec.GenericResponses) == 0 {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if !hasFirst {
					firstReq = cand.Spec.GenericRequests
					firstResp = cand.Spec.GenericResponses
					hasFirst = true
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if sameRequests(firstReq, cand.Spec.GenericRequests) && !sameGenericResponses(firstResp, cand.Spec.GenericResponses) {
					bucketDiff = true
					return integrations.ShapeBucketClaimStop, nil
				}
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			_, _ = idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, querySlots, qOpts, integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}, nil, probe)
			if echo != nil {
				echo.setPollBucketDiff(mockDb, echoEp, res.BucketSig, bucketDiff)
			}
		}
	}

	// Repeatable reads never consume and never mark shared spentBits.
	var claimHookRaw []byte
	var claimHookOK bool
	if hasPayloadHook() && live.IsTDS && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
		claimHookRaw, claimHookOK = applyGenericPayloadHook(liveRaw)
	}
	type mayServeRefuseKey struct {
		reqHash  uint64
		masked   bool
		lifetime models.Lifetime
	}
	var refusedMayServe map[mayServeRefuseKey]struct{}
	candMayServeKey := func(cand *models.Mock) (mayServeRefuseKey, bool) {
		recRaw, okR := mockRecordedRawBounded(cand)
		if !okR || len(recRaw) == 0 {
			return mayServeRefuseKey{}, false
		}
		return mayServeRefuseKey{
			reqHash:  sentKey([][]byte{recRaw}),
			masked:   genericMockHasRequestMask(cand),
			lifetime: cand.TestModeInfo.Lifetime,
		}, true
	}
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
		if checkBgMembership && (!integrations.InBackground(mockDb, cand.Name) && !genericOutsideMockBelongsToNoTest(mockDb, cand) || (!live.IsTDS && genericMockInFuturePause(mockDb, cand))) {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		var msKey mayServeRefuseKey
		var hasMSKey bool
		if len(refusedMayServe) > 0 {
			msKey, hasMSKey = candMayServeKey(cand)
			if hasMSKey {
				if _, dupRef := refusedMayServe[msKey]; dupRef {
					sawRuleAFail = true
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
			}
		}
		// Verify candidate safe slots (and UUID when requireExactUUID) directly
		// before checking clock distance and serving.
		noteGenericCandidateVisitForTest()
		if !genericReadCandidateSafeSlotsMatch(mockDb, idx, cand, live, requireExactUUID, provenWeekday) {
			sawOtherSkip = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		if genericMockHasRequestMask(cand) && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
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
		if checkBgMembership && live.IsTDS {
			if okOpen, _ := openTestTDSOutsideReadAllowed(mockDb, cand, sentReq, liveRaw, liveFilterSlots, allMocks, &poolCache, candOpts); !okOpen {
				sawRuleAFail = true
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
		} else if !outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true, false, true, claimHookRaw, claimHookOK) {
			sawRuleAFail = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		if !genericFinalMayServe(mockDb, cand, reqBuff, allMocks) {
			if !hasMSKey {
				msKey, hasMSKey = candMayServeKey(cand)
			}
			if hasMSKey {
				if refusedMayServe == nil {
					refusedMayServe = make(map[mayServeRefuseKey]struct{}, 4)
				}
				refusedMayServe[msKey] = struct{}{}
			}
			sawRuleAFail = true
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		if ctx != nil && ctx.Err() != nil {
			return integrations.ShapeBucketClaimStop, ctx.Err()
		}
		if bucketDiff {
			if isOutsideServedOnDB(mockDb, cand) || integrations.IsRecordingUsed(mockDb, cand) {
				return integrations.ShapeBucketClaimAlreadySpent, nil
			}
			if !tryClaimOutsideServedOnDB(mockDb, cand) {
				return integrations.ShapeBucketClaimAlreadySpent, nil
			}
			wonMock = cand
			return integrations.ShapeBucketClaimWon, nil
		}
		wonMock = cand
		return integrations.ShapeBucketClaimWonKeepUnspent, nil
	}
	if bucketDiff {
		isNameSpent := func(name string) bool {
			if name == "" {
				return false
			}
			m := &models.Mock{Name: name}
			return isOutsideServedOnDB(mockDb, m) || integrations.IsRecordingUsed(mockDb, m)
		}
		stepOpts := integrations.ShapeBucketClaimOpts{RepeatableRead: false, MaxLooks: 64}
		claimRes, err := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, querySlots, qOpts, stepOpts, isNameSpent, tryClaim)
		if refuseBadDate {
			return nil, true, false
		}
		if err == nil && claimRes.Won && wonMock != nil {
			markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, wonMock)
			if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
				echo.setPollBucketLast(mockDb, echoEp, res.BucketSig, wonMock)
			}
			return wonMock, false, false
		}
		if err == nil && (claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
			claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNoCandidates) {
			if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
				if last := echo.getPollBucketLast(mockDb, echoEp, res.BucketSig); last != nil && !isRefusedMock(refused, last) && genericFinalMayServe(mockDb, last, reqBuff, allMocks) {
					return last, false, false
				}
			}
			var repeatMock *models.Mock
			repeatTry := func(recIdx uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
				pos := resolveGenericPoolIdxByName(allMocks, &byName, recIdx, name)
				if pos < 0 {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				cand := allMocks[pos]
				if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if candEligible != nil && !candEligible(cand) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if checkBgMembership && (outsideMockOwnedByTest(mockDb, cand) || (!live.IsTDS && genericMockInFuturePause(mockDb, cand))) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if checkBgMembership && !integrations.InBackground(mockDb, cand.Name) && !genericOutsideMockBelongsToNoTest(mockDb, cand) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if !genericReadCandidateSafeSlotsMatch(mockDb, idx, cand, live, requireExactUUID, provenWeekday) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if !genericFinalMayServe(mockDb, cand, reqBuff, allMocks) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				repeatMock = cand
				return integrations.ShapeBucketClaimWonKeepUnspent, nil
			}
			repRes, repErr := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, querySlots, qOpts, integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}, nil, repeatTry)
			if repErr == nil && repRes.Won && repeatMock != nil {
				return repeatMock, false, false
			}
			return nil, false, false
		}
		if claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded ||
			(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll && sawRuleAFail && !sawOtherSkip) {
			return nil, false, true
		}
		return nil, false, false
	}
	claimOpts := integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}
	claimRes, err := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, querySlots, qOpts, claimOpts, nil, tryClaim)
	if refuseBadDate {
		return nil, true, false
	}
	if claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded ||
		(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll && sawRuleAFail && !sawOtherSkip) {
		return nil, false, true
	}
	if err != nil || !claimRes.Won || wonMock == nil {
		return nil, false, false
	}
	return wonMock, false, false
}

type sharedMarkedReadEntry struct {
	mock  *models.Mock
	slots []integrations.ShapeBucketSlot
}

type markedClearMaskGroup struct {
	slotCount int
	clearMask uint64
	single    map[uint64]int
	multi     map[uint64][]int
}

func (g *markedClearMaskGroup) add(h uint64, pos int) {
	prev, exists := g.single[h]
	if !exists {
		g.single[h] = pos
		return
	}
	if g.multi == nil {
		g.multi = make(map[uint64][]int, 4)
	}
	if len(g.multi[h]) == 0 {
		g.multi[h] = []int{prev, pos}
	} else {
		g.multi[h] = append(g.multi[h], pos)
	}
}

type sharedMarkedShapeIndex struct {
	groups              []markedClearMaskGroup
	writeGroups         []markedClearMaskGroup
	unindexed           []int
	writeUnindexed      []int
	allSameAnswer       bool
	allPureMasked       bool
	pureMaskedSlotCount int
	appMade             *genericShapeAppMadeInfo
}

type sharedMarkedReadPool struct {
	byShape       map[string][]sharedMarkedReadEntry
	mergedByShape map[string][]sharedMarkedReadEntry
	byShapeIdx    map[string]*sharedMarkedShapeIndex
	unparsed      []sharedMarkedReadEntry
	hasAny        bool
}

func hashMarkedClearSlots(slots []integrations.ShapeBucketSlot, clearMask uint64) uint64 {
	h := fnv.New64a()
	var lenBuf [8]byte
	for i, sl := range slots {
		if clearMask&(uint64(1)<<uint(i)) == 0 {
			continue
		}
		v := strings.TrimSpace(sl.Value)
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(v)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(v))
	}
	return h.Sum64()
}

func buildSharedMarkedShapeIndex(_ string, entries []sharedMarkedReadEntry) *sharedMarkedShapeIndex {
	if len(entries) <= 16 {
		return nil
	}
	needWriteGroups := false
	for _, e := range entries {
		for _, sl := range e.slots {
			if sl.Class == integrations.ShapeBucketSlotUUID && !sl.IsNullOrAbsent {
				needWriteGroups = true
				break
			}
		}
		if needWriteGroups {
			break
		}
	}
	type maskKey struct {
		slotCount int
		clearMask uint64
	}
	groupPos := make(map[maskKey]int, 2)
	var writeGroupPos map[maskKey]int
	if needWriteGroups {
		writeGroupPos = make(map[maskKey]int, 2)
	}
	idx := &sharedMarkedShapeIndex{
		allSameAnswer: len(entries) > 0,
		allPureMasked: len(entries) > 0,
		appMade: computeGenericShapeAppMadeInfo(len(entries), func(fn func(m *models.Mock, slots []integrations.ShapeBucketSlot)) {
			for _, e := range entries {
				fn(e.mock, e.slots)
			}
		}),
	}
	var firstAnsHash [32]byte
	haveAnsHash := false
	for i, e := range entries {
		if idx.allSameAnswer {
			ans := genericCanonicalAnswerBytesForPause(e.mock)
			if len(ans) == 0 {
				idx.allSameAnswer = false
			} else {
				sum := sha256.Sum256(ans)
				if !haveAnsHash {
					firstAnsHash = sum
					haveAnsHash = true
				} else if sum != firstAnsHash {
					idx.allSameAnswer = false
				}
			}
		}
		if e.mock == nil || len(e.slots) == 0 || len(e.slots) > 64 {
			idx.allPureMasked = false
			idx.unindexed = append(idx.unindexed, i)
			if needWriteGroups {
				idx.writeUnindexed = append(idx.writeUnindexed, i)
			}
			continue
		}
		if idx.pureMaskedSlotCount == 0 {
			idx.pureMaskedSlotCount = len(e.slots)
		} else if idx.pureMaskedSlotCount != len(e.slots) {
			idx.allPureMasked = false
		}
		rpm := mocknoise.NewRequestPlaceMatcher(e.mock)
		allowed, namedOnly := genericAllowsPerPlaceIndexing(e.mock, rpm)
		if !allowed || (namedOnly && genericSlotsHavePositionalUnnamed(e.slots)) {
			idx.allPureMasked = false
			idx.unindexed = append(idx.unindexed, i)
			if needWriteGroups {
				idx.writeUnindexed = append(idx.writeUnindexed, i)
			}
			continue
		}
		var strictMask genericStrictPIIKindMask
		if !rpm.AllowsPerPlaceIndexing() && len(e.mock.Spec.Metadata) > 0 {
			strictMask, _ = genericPIIFieldsStrictValueKinds(e.mock.Spec.Metadata[models.PIIFieldsMetadataKey])
		}
		var clearMask uint64
		var writeClearMask uint64
		for p, sl := range e.slots {
			if sl.IsNullOrAbsent {
				idx.allPureMasked = false
				continue
			}
			if sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUnsafe ||
				isGenericUnsafeFieldName(sl.FieldName) || idx.appMade.hasField(sl.FieldName) {
				idx.allPureMasked = false
				continue
			}
			rv := strings.TrimSpace(sl.Value)
			if rv == "" || isTDSWeekdayFieldName(sl.FieldName) || isSingleDigitWeekdayVal(rv) {
				idx.allPureMasked = false
				continue
			}
			if rpm.IsPlaceMasked(sl.FieldName, rv) || (strictMask != 0 && genericValueMayMatchStrictPIIKind(rv, strictMask)) {
				ev := rpm.EvalPlace(sl.FieldName, rv, rv)
				if ev.Kind == "noise_within" {
					idx.allPureMasked = false
				}
				continue
			}
			idx.allPureMasked = false
			clearMask |= uint64(1) << uint(p)
			if needWriteGroups && sl.Class != integrations.ShapeBucketSlotUUID {
				writeClearMask |= uint64(1) << uint(p)
			}
		}
		if clearMask == 0 {
			idx.unindexed = append(idx.unindexed, i)
		} else {
			mk := maskKey{slotCount: len(e.slots), clearMask: clearMask}
			gp, ok := groupPos[mk]
			if !ok {
				gp = len(idx.groups)
				groupPos[mk] = gp
				idx.groups = append(idx.groups, markedClearMaskGroup{
					slotCount: len(e.slots),
					clearMask: clearMask,
					single:    make(map[uint64]int, len(entries)),
				})
			}
			h := hashMarkedClearSlots(e.slots, clearMask)
			idx.groups[gp].add(h, i)
		}
		if needWriteGroups {
			if writeClearMask == 0 {
				idx.writeUnindexed = append(idx.writeUnindexed, i)
			} else {
				wmk := maskKey{slotCount: len(e.slots), clearMask: writeClearMask}
				wgp, ok := writeGroupPos[wmk]
				if !ok {
					wgp = len(idx.writeGroups)
					writeGroupPos[wmk] = wgp
					idx.writeGroups = append(idx.writeGroups, markedClearMaskGroup{
						slotCount: len(e.slots),
						clearMask: writeClearMask,
						single:    make(map[uint64]int, len(entries)),
					})
				}
				wh := hashMarkedClearSlots(e.slots, writeClearMask)
				idx.writeGroups[wgp].add(wh, i)
			}
		}
	}
	if len(idx.groups) == 0 && len(idx.unindexed) == 0 {
		return nil
	}
	return idx
}

func (idx *sharedMarkedShapeIndex) lookup(entries []sharedMarkedReadEntry, liveSlots []integrations.ShapeBucketSlot) []sharedMarkedReadEntry {
	return lookupMarkedClearGroups(entries, liveSlots, idx.groups, idx.unindexed)
}

func (idx *sharedMarkedShapeIndex) lookupWriteNoUUID(entries []sharedMarkedReadEntry, liveSlots []integrations.ShapeBucketSlot) []sharedMarkedReadEntry {
	if len(idx.writeGroups) == 0 && len(idx.writeUnindexed) == 0 {
		return lookupMarkedClearGroups(entries, liveSlots, idx.groups, idx.unindexed)
	}
	return lookupMarkedClearGroups(entries, liveSlots, idx.writeGroups, idx.writeUnindexed)
}

func lookupMarkedClearGroups(entries []sharedMarkedReadEntry, liveSlots []integrations.ShapeBucketSlot, groups []markedClearMaskGroup, unindexed []int) []sharedMarkedReadEntry {
	if len(entries) == 0 || len(liveSlots) == 0 || len(liveSlots) > 64 {
		return entries
	}
	nLive := len(liveSlots)
	var matchedIdx []int
	singleSlice := false
	for gi := range groups {
		g := &groups[gi]
		if g.slotCount != nLive {
			continue
		}
		h := hashMarkedClearSlots(liveSlots, g.clearMask)
		if hits := g.multi[h]; len(hits) > 0 {
			if len(matchedIdx) == 0 && len(unindexed) == 0 && len(groups) == 1 {
				matchedIdx = hits
				singleSlice = true
				break
			}
			matchedIdx = append(matchedIdx, hits...)
		} else if pos, hit := g.single[h]; hit {
			matchedIdx = append(matchedIdx, pos)
		}
	}
	if len(unindexed) > 0 {
		matchedIdx = append(matchedIdx, unindexed...)
	}
	if len(matchedIdx) == 0 {
		return nil
	}
	if !singleSlice && len(matchedIdx) > 1 {
		sort.Ints(matchedIdx)
	}
	out := make([]sharedMarkedReadEntry, 0, len(matchedIdx))
	for _, pos := range matchedIdx {
		out = append(out, entries[pos])
	}
	return out
}

type sharedMarkedReadCall struct {
	done chan struct{}
	pool *sharedMarkedReadPool
}

// genericMarkedReadBatchedPasses counts shared batched passes over >256 marked
// recordings for tests.
var genericMarkedReadBatchedPasses atomic.Int64

func resetGenericMarkedReadBatchedPasses() {
	genericMarkedReadBatchedPasses.Store(0)
}

func extractGenericMarkedReadShapeAndSlots(m *models.Mock) (string, []integrations.ShapeBucketSlot, bool) {
	if m == nil || len(m.Spec.GenericRequests) != 1 {
		return "", nil, false
	}
	raw, okRaw := mockRecordedRawBounded(m)
	if !okRaw || len(raw) == 0 || len(raw) > maxGenericDynamicValBytes || isGenericOutsideHandshakeOrLogin(raw) {
		return "", nil, false
	}
	reqBuff := [][]byte{raw}
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		canonResp := genericCanonicalAnswerBytesForPause(m)
		answerHasData := len(canonResp) > 0 && !integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, canonResp)
		shape, _, slots, ok := extractTDSShapeBucket(raw, nil, true, answerHasData)
		return shape, slots, ok
	}
	if shape, _, slots, ok := extractGenericJSONShapeBucket(reqBuff, raw); ok {
		return shape, slots, true
	}
	if shape, _, slots, ok := extractGenericTextShapeBucket(reqBuff, raw); ok {
		return shape, slots, true
	}
	return "", nil, false
}

func buildSharedMarkedReadPool(allMocks []*models.Mock) *sharedMarkedReadPool {
	var marked []*models.Mock
	for _, m := range allMocks {
		if m == nil || len(m.Spec.GenericResponses) == 0 {
			continue
		}
		if !genericMockHasRequestMask(m) {
			continue
		}
		marked = append(marked, m)
	}
	if len(marked) == 0 {
		return &sharedMarkedReadPool{hasAny: false}
	}
	sort.SliceStable(marked, func(i, j int) bool {
		return earlierRecordedGeneric(marked[i], marked[j])
	})
	out := &sharedMarkedReadPool{
		byShape:    make(map[string][]sharedMarkedReadEntry, 4),
		byShapeIdx: make(map[string]*sharedMarkedShapeIndex, 4),
		hasAny:     true,
	}
	for _, m := range marked {
		if raw, okR := mockRecordedRawBounded(m); okR && isGenericOutsideHandshakeOrLogin(raw) {
			continue
		}
		if sh, slots, ok := extractGenericMarkedReadShapeAndSlots(m); ok && sh != "" {
			out.byShape[sh] = append(out.byShape[sh], sharedMarkedReadEntry{mock: m, slots: slots})
		} else {
			out.unparsed = append(out.unparsed, sharedMarkedReadEntry{mock: m})
		}
	}
	for sh, list := range out.byShape {
		if shIdx := buildSharedMarkedShapeIndex(sh, list); shIdx != nil {
			out.byShapeIdx[sh] = shIdx
			if len(list) > genericShapeBucketBigShapeThreshold {
				// Release per-entry slot slices once O(1) index/metadata is
				// built; matched candidates re-extract slots ephemerally.
				for i := range list {
					list[i].slots = nil
				}
			}
		}
	}
	if len(out.unparsed) > 0 && len(out.byShape) > 0 {
		out.mergedByShape = make(map[string][]sharedMarkedReadEntry, len(out.byShape))
		for sh, bySh := range out.byShape {
			merged := make([]sharedMarkedReadEntry, 0, len(bySh)+len(out.unparsed))
			i, j := 0, 0
			for i < len(bySh) && j < len(out.unparsed) {
				if earlierRecordedGeneric(bySh[i].mock, out.unparsed[j].mock) {
					merged = append(merged, bySh[i])
					i++
				} else {
					merged = append(merged, out.unparsed[j])
					j++
				}
			}
			merged = append(merged, bySh[i:]...)
			merged = append(merged, out.unparsed[j:]...)
			out.mergedByShape[sh] = merged
		}
	}
	return out
}

func (p *sharedMarkedReadPool) forShape(shapeKey string) []sharedMarkedReadEntry {
	if p == nil || !p.hasAny {
		return nil
	}
	if len(p.unparsed) == 0 {
		bySh := p.byShape[shapeKey]
		return bySh[:len(bySh):len(bySh)]
	}
	if merged, ok := p.mergedByShape[shapeKey]; ok {
		return merged[:len(merged):len(merged)]
	}
	return p.unparsed[:len(p.unparsed):len(p.unparsed)]
}

func (s *genericDynamicEchoState) getOrBuildSharedMarkedReads(
	ctx context.Context,
	db integrations.MockMemDb,
	echoEpoch uint64,
	allMocks []*models.Mock,
) *sharedMarkedReadPool {
	if s == nil || db == nil || len(allMocks) == 0 || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	structGen := genericStructuralStagingGen(db)
	n, first, mid, last := sliceEdges(allMocks)
	key := sharedRuleAPoolMetaKey{
		epoch:    echoEpoch,
		stageGen: structGen,
		n:        n,
		first:    first,
		mid:      mid,
		last:     last,
	}
	s.markedReadMu.Lock()
	if s.markedReadCache != nil {
		if cached, hit := s.markedReadCache[key]; hit {
			s.markedReadMu.Unlock()
			return cached
		}
	}
	if s.markedReadInFlight != nil {
		if call, running := s.markedReadInFlight[key]; running {
			s.markedReadMu.Unlock()
			if ctx != nil {
				select {
				case <-call.done:
					if call.pool != nil || ctx.Err() != nil {
						return call.pool
					}
					return buildSharedMarkedReadPool(allMocks)
				case <-ctx.Done():
					return nil
				}
			}
			<-call.done
			if call.pool != nil {
				return call.pool
			}
			return buildSharedMarkedReadPool(allMocks)
		}
	}
	call := &sharedMarkedReadCall{done: make(chan struct{})}
	if s.markedReadInFlight == nil {
		s.markedReadInFlight = make(map[sharedRuleAPoolMetaKey]*sharedMarkedReadCall)
	}
	s.markedReadInFlight[key] = call
	s.markedReadMu.Unlock()

	pool := buildSharedMarkedReadPool(allMocks)
	save := pool != nil && (ctx == nil || ctx.Err() == nil)
	s.mu.Lock()
	sameEpoch := s.epoch == echoEpoch
	s.mu.Unlock()

	s.markedReadMu.Lock()
	call.pool = pool
	if save && sameEpoch {
		if s.markedReadCache == nil {
			s.markedReadCache = make(map[sharedRuleAPoolMetaKey]*sharedMarkedReadPool)
		}
		if _, exists := s.markedReadCache[key]; !exists {
			if len(s.markedReadOrder) >= 8 {
				evict := s.markedReadOrder[0]
				s.markedReadOrder = s.markedReadOrder[1:]
				delete(s.markedReadCache, evict)
			}
			s.markedReadOrder = append(s.markedReadOrder, key)
		}
		s.markedReadCache[key] = pool
	}
	delete(s.markedReadInFlight, key)
	close(call.done)
	s.markedReadMu.Unlock()
	return pool
}

func collectGenericMarkedEntriesForShape(mocks []*models.Mock, shapeKey string) []sharedMarkedReadEntry {
	if len(mocks) == 0 || shapeKey == "" {
		return nil
	}
	var marked []*models.Mock
	for _, m := range mocks {
		if m == nil || len(m.Spec.GenericResponses) == 0 || !genericMockHasRequestMask(m) {
			continue
		}
		marked = append(marked, m)
	}
	if len(marked) == 0 {
		return nil
	}
	return buildSharedMarkedReadPool(marked).forShape(shapeKey)
}

func getOrBuildGenericMarkedReadList(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	shapeKey string,
	allMocks []*models.Mock,
) []sharedMarkedReadEntry {
	if len(allMocks) == 0 || shapeKey == "" {
		return nil
	}
	var pool *sharedMarkedReadPool
	if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
		pool = echo.getOrBuildSharedMarkedReads(ctx, mockDb, echoEp, allMocks)
	} else {
		pool = buildSharedMarkedReadPool(allMocks)
	}
	return pool.forShape(shapeKey)
}

func markedEntryFastRejectsLive(entry sharedMarkedReadEntry, rpm *mocknoise.RequestPlaceMatcher, live GenericShapeBucketLive) bool {
	if len(entry.slots) == 0 || len(entry.slots) != len(live.Slots) {
		return false
	}
	for i, lsl := range live.Slots {
		rsl := entry.slots[i]
		if lsl.IsNullOrAbsent && rsl.IsNullOrAbsent {
			continue
		}
		if lsl.Class == integrations.ShapeBucketSlotDate || lsl.Class == integrations.ShapeBucketSlotUUID || lsl.Class == integrations.ShapeBucketSlotUnsafe {
			continue
		}
		if rsl.Class == integrations.ShapeBucketSlotDate || rsl.Class == integrations.ShapeBucketSlotUUID || rsl.Class == integrations.ShapeBucketSlotUnsafe {
			continue
		}
		rv := strings.TrimSpace(rsl.Value)
		lv := strings.TrimSpace(lsl.Value)
		if rv == lv {
			continue
		}
		if rpm != nil && rpm.IsPlaceMasked(lsl.FieldName, rv) {
			continue
		}
		if isTDSWeekdayFieldName(lsl.FieldName) || (isSingleDigitWeekdayVal(rv) && isSingleDigitWeekdayVal(lv)) {
			continue
		}
		if isPlainNumericWord(rv) && isPlainNumericWord(lv) {
			continue
		}
		return true
	}
	return false
}

// genericMarkedRowUnmarkedSlotsAllowed
// genericMarkedRowUnmarkedSlotsAllowedWithRPM evaluates per-place request
// equality using mocknoise.RequestPlaceMatcher with Generic's clear-place
// clock/weekday judge:
// - Rule (a): any unmasked place judged different (or compound clear-segment
// mismatch / extra separator) rejects immediately.
// - Rule (b): masked places never excuse any clear mismatch.
// - Returns both allowed and PlacesSummary so callers know whether clear
// places decided or all places were masked (Rule d).
func genericMarkedRowUnmarkedSlotsAllowedWithRPM(
	cand *models.Mock,
	nc *util.NoiseChecker,
	rpm *mocknoise.RequestPlaceMatcher,
	recSlots, liveSlots []integrations.ShapeBucketSlot,
	baseOpts dynamicval.Options,
) (bool, mocknoise.PlacesSummary) {
	return genericMarkedRowUnmarkedSlotsAllowedWithAppMade(cand, nc, rpm, recSlots, liveSlots, baseOpts, nil)
}

func genericMarkedRowUnmarkedSlotsAllowedWithAppMade(
	cand *models.Mock,
	nc *util.NoiseChecker,
	rpm *mocknoise.RequestPlaceMatcher,
	recSlots, liveSlots []integrations.ShapeBucketSlot,
	baseOpts dynamicval.Options,
	appMade *genericShapeAppMadeInfo,
) (bool, mocknoise.PlacesSummary) {
	if cand == nil {
		return true, mocknoise.PlacesSummary{}
	}
	if len(recSlots) == 0 || len(recSlots) != len(liveSlots) {
		return true, mocknoise.PlacesSummary{}
	}
	if rpm == nil {
		rpm = mocknoise.NewRequestPlaceMatcher(cand)
	}
	recAt := cand.Spec.ReqTimestampMock
	nowAt := baseOpts.Now
	var placesBuf [16]mocknoise.RequestPlace
	var places []mocknoise.RequestPlace
	if len(liveSlots) <= len(placesBuf) {
		places = placesBuf[:0]
	} else {
		places = make([]mocknoise.RequestPlace, 0, len(liveSlots))
	}
	slotByIdx := make([]int, 0, len(liveSlots))
	for i, lsl := range liveSlots {
		rsl := recSlots[i]
		if lsl.IsNullOrAbsent && rsl.IsNullOrAbsent {
			continue
		}
		rv := strings.TrimSpace(rsl.Value)
		lv := strings.TrimSpace(lsl.Value)
		expandJSON := len(rv) >= 2 && (rv[0] == '{' || rv[0] == '[') && len(lv) >= 2 && (lv[0] == '{' || lv[0] == '[')
		places = append(places, mocknoise.RequestPlace{
			Path:       lsl.FieldName,
			Recorded:   rv,
			Live:       lv,
			ExpandJSON: expandJSON,
		})
		slotByIdx = append(slotByIdx, i)
	}
	if len(places) == 0 {
		return true, mocknoise.PlacesSummary{AllMaskedOrEmpty: true, AllMaskedFormOK: true}
	}
	isBareReceiptWrite := false
	if recRaw, okR := mockRecordedRawBounded(cand); okR && isTDSOutsideWritePacket(recRaw) && genericMockIsBareReceipt(cand) {
		isBareReceiptWrite = true
	}
	posIdx := 0
	appMadeDiffs := 0
	clearJudge := func(path, rv, lv string) mocknoise.PlaceVerdict {
		var rsl, lsl integrations.ShapeBucketSlot
		if posIdx < len(slotByIdx) {
			si := slotByIdx[posIdx]
			rsl, lsl = recSlots[si], liveSlots[si]
		}
		if rsl.Class == integrations.ShapeBucketSlotDate && lsl.Class == integrations.ShapeBucketSlotDate {
			sdOpts := baseOpts
			sdOpts.FieldName = path
			if !recAt.IsZero() {
				sdOpts.RecordedAt = recAt
			}
			v, k, _ := dynamicval.MatchFieldValueVerdict(path, rv, lv, sdOpts)
			if (v == dynamicval.VerdictAppMinted && k == dynamicval.KindTimestamp) || dynamicval.SameClockDistance(rv, lv, sdOpts) {
				return mocknoise.PlaceDynamic
			}
			return mocknoise.PlaceDifferent
		}
		if isTDSWeekdayFieldName(path) || (isSingleDigitWeekdayVal(rv) && isSingleDigitWeekdayVal(lv)) {
			if tdsWeekdayPairFitsDates(rv, recAt, lv, nowAt, baseOpts.AppZone) {
				return mocknoise.PlaceDynamic
			}
			return mocknoise.PlaceDifferent
		}
		if appMade.hasField(path) && (baseOpts.IsKnownRecordedValue == nil || !baseOpts.IsKnownRecordedValue(lv)) {
			v, k, _ := dynamicval.MatchFieldValueVerdict(path, rv, lv, baseOpts)
			if v == dynamicval.VerdictAppMinted || isTDSReadUUIDPair(k, rv, lv) || (dynamicval.IsUUID(rv) && dynamicval.IsUUID(lv)) {
				appMadeDiffs++
				return mocknoise.PlaceDynamic
			}
		}
		if isBareReceiptWrite && rsl.Class == integrations.ShapeBucketSlotUUID && lsl.Class == integrations.ShapeBucketSlotUUID &&
			dynamicval.IsUUID(rv) && dynamicval.IsUUID(lv) &&
			(baseOpts.IsKnownRecordedValue == nil || !baseOpts.IsKnownRecordedValue(lv)) {
			if v, k, _ := dynamicval.MatchFieldValueVerdict(path, rv, lv, baseOpts); v == dynamicval.VerdictAppMinted && k == dynamicval.KindUUID {
				return mocknoise.PlaceDynamic
			}
		}
		return mocknoise.PlaceDifferent
	}
	var evalBuf [16]mocknoise.PlaceEval
	var dst []mocknoise.PlaceEval
	if len(places) <= len(evalBuf) {
		dst = evalBuf[:len(places)]
	} else {
		dst = make([]mocknoise.PlaceEval, len(places))
	}
	// Evaluate place by place so clearJudge always sees the matching slot class.
	var summary mocknoise.PlacesSummary
	summary.Verdicts = dst
	summary.AllMaskedFormOK = true
	for pi, p := range places {
		posIdx = pi
		ev := rpm.EvalPlaceWithJudge(p.Path, p.Recorded, p.Live, clearJudge)
		if p.ExpandJSON && ev.Verdict != mocknoise.PlaceEqual {
			if jSum, okJ := rpm.CompareJSONPlace(p.Path, p.Recorded, p.Live); okJ {
				summary.EqualCount += jSum.EqualCount
				summary.DifferentCount += jSum.DifferentCount
				summary.MaskedCount += jSum.MaskedCount
				summary.DynamicCount += jSum.DynamicCount
				if jSum.HasClearMismatch {
					summary.HasClearMismatch = true
					return false, summary
				}
				if jSum.HasClearDecision {
					summary.HasClearDecision = true
				}
				if !jSum.AllMaskedFormOK {
					summary.AllMaskedFormOK = false
				}
				dst[pi] = mocknoise.PlaceEval{Verdict: mocknoise.PlaceEqual, Kind: "json_partial_mask"}
				continue
			}
		}
		dst[pi] = ev
		switch ev.Verdict {
		case mocknoise.PlaceEqual:
			summary.EqualCount++
			summary.HasClearDecision = true
		case mocknoise.PlaceDynamic:
			summary.DynamicCount++
			summary.HasClearDecision = true
		case mocknoise.PlaceMasked:
			summary.MaskedCount++
			if !ev.FormCompatible {
				summary.AllMaskedFormOK = false
			}
		default:
			summary.DifferentCount++
			summary.HasClearMismatch = true
			return false, summary
		}
	}
	if appMadeDiffs > 0 && !appMade.allowsCandidate(appMadeDiffs, summary.EqualCount) {
		summary.HasClearMismatch = true
		return false, summary
	}
	summary.AllMaskedOrEmpty = !summary.HasClearMismatch && !summary.HasClearDecision
	_ = nc
	return true, summary
}

func matchOneGenericMarkedRead(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	echo *genericDynamicEchoState,
	echoEpoch uint64,
	entry sharedMarkedReadEntry,
	sentReq *sentRequest,
	liveRaw []byte,
	live GenericShapeBucketLive,
	liveFilterSlots []outsideReadFilterSlot,
	livePrep *preparedGenericPayload,
	recPrepOverride *preparedGenericPayload,
	qOpts integrations.ShapeBucketQueryOpts,
	allMocks []*models.Mock,
	poolCache **outsideRuleAPoolMetaCache,
	baseOpts dynamicval.Options,
	candEligible func(*models.Mock) bool,
	inOpenTest bool,
) bool {
	cand := entry.mock
	if cand == nil || len(cand.Spec.GenericResponses) == 0 {
		return false
	}
	if candEligible != nil && !candEligible(cand) {
		return false
	}
	if inOpenTest && outsideMockOwnedByTest(mockDb, cand) {
		return false
	}
	if len(entry.slots) == 0 {
		_, entry.slots, _ = extractGenericMarkedReadShapeAndSlots(cand)
	}
	rpm := mocknoise.NewRequestPlaceMatcher(cand)
	if markedEntryFastRejectsLive(entry, rpm, live) {
		return false
	}
	candOpts := baseOpts
	candOpts.RecordedAt = cand.Spec.ReqTimestampMock
	if candOpts.AppZone == nil {
		candOpts.AppZone = qOpts.AppZone
	}
	var placeSummary mocknoise.PlacesSummary
	if !live.IsTDS || !strings.Contains(live.ShapeKey, ":in:") {
		var markedAppMade *genericShapeAppMadeInfo
		if echo != nil && len(allMocks) > 0 {
			if mp := echo.getOrBuildSharedMarkedReads(ctx, mockDb, echoEpoch, allMocks); mp != nil {
				if si := mp.byShapeIdx[live.ShapeKey]; si != nil {
					markedAppMade = si.appMade
				} else if bySh := mp.byShape[live.ShapeKey]; len(bySh) >= 2 {
					markedAppMade = computeGenericShapeAppMadeInfo(len(bySh), func(fn func(m *models.Mock, slots []integrations.ShapeBucketSlot)) {
						for _, e := range bySh {
							fn(e.mock, e.slots)
						}
					})
				}
			}
			if markedAppMade == nil {
				markedAppMade = getOrBuildGenericShapeAppMadeInfo(mockDb, live.ShapeKey, allMocks, nil)
			}
		}
		var slotsOK bool
		slotsOK, placeSummary = genericMarkedRowUnmarkedSlotsAllowedWithAppMade(cand, nil, rpm, entry.slots, live.Slots, candOpts, markedAppMade)
		if !slotsOK {
			return false
		}
	}
	recRaw, okRec := mockRecordedRawBounded(cand)
	if !okRec || len(recRaw) == 0 {
		return false
	}
	if bytes.Equal(recRaw, liveRaw) {
		return true
	}
	// Rule (d) with a test open: when nothing in
	// clear decides on a PII-masked recording, never borrow an outside/startup
	// recording for an open test's callers. Explicit non-PII user Mock.Noise
	// marks on legacy/TDS outside rows continue through openTestTDSOutsideReadAllowed.
	if inOpenTest && placeSummary.AllMaskedOrEmpty && !placeSummary.HasClearDecision &&
		!integrations.OwnedByOpenTest(mockDb, cand) &&
		(models.MockHasPIIMaskedValues(cand) || strings.TrimSpace(cand.Spec.Metadata[mocknoise.PIIMetadataKey]) != "") {
		return false
	}
	if genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, nil, liveRaw, baseOpts) ||
		!genericLearnedMarkAllowsCandidate(ctx, mockDb, nil, liveRaw, cand, allMocks, baseOpts) {
		return false
	}
	if live.IsTDS {
		okTDS, _ := openTestTDSOutsideReadAllowed(mockDb, cand, sentReq, liveRaw, liveFilterSlots, allMocks, poolCache, candOpts)
		return okTDS
	}
	var nc *util.NoiseChecker
	if len(cand.Noise) > 0 {
		if echo != nil {
			nc = echo.getNoiseChecker(cand.Noise)
		} else {
			nc = util.NewNoiseChecker(cand.Noise)
		}
	}
	if nc != nil && sentReq != nil && (sentReq.isRecorded(cand.Spec.GenericRequests, nc, false) || sentReq.isRecordedMasked(cand.Spec.GenericRequests, nc)) {
		return true
	}
	if !outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allMocks, poolCache, candOpts, true, false, true, nil, false) {
		return false
	}
	recPrep := recPrepOverride
	if recPrep == nil && echo != nil {
		recPrep = echo.getOrPrepareCandidate(cand, echoEpoch)
	}
	if recPrep == nil {
		recPrep = prepareGenericPayload(recRaw, false)
	}
	if recPrep == nil || livePrep == nil {
		return false
	}
	work := 0
	res := matchGenericDynamicPreparedWithArraysNoise(ctx, recPrep, livePrep, candOpts, nil, genericDynamicScopeKey{}, false, true, nc, &work)
	return res.matched && !res.aborted && res.unclearCount <= res.maskedInlineCount
}

// matchGenericMarkedReads compares ONLY the marked recordings of live.ShapeKey
// in recorded order, once per call. Shapes with <= 256 marked recordings run
// directly per call; shapes with > 256 marked recordings share ONE batched pass
// across all concurrent callers via RunShapeBucketBatchedFallback.
func decideAllMaskedGenericShapeRuleD(
	mockDb integrations.MockMemDb,
	entries []sharedMarkedReadEntry,
	shIdx *sharedMarkedShapeIndex,
	live GenericShapeBucketLive,
	qOpts integrations.ShapeBucketQueryOpts,
	baseOpts dynamicval.Options,
	candEligible func(*models.Mock) bool,
	inOpenTest bool,
) (handled bool, chosen *models.Mock) {
	if shIdx == nil || !shIdx.allPureMasked || len(entries) <= 16 || shIdx.pureMaskedSlotCount != len(live.Slots) {
		return false, nil
	}
	entrySlots := func(e sharedMarkedReadEntry) []integrations.ShapeBucketSlot {
		if len(e.slots) > 0 {
			return e.slots
		}
		_, sl, ok := extractGenericMarkedReadShapeAndSlots(e.mock)
		if !ok {
			return nil
		}
		return sl
	}
	if inOpenTest {
		// Open test: nothing in clear decides -> only the test's own unused
		// recordings (each once), never outside/startup recordings.
		var cands []mocknoise.MaskedCandidate
		for i, e := range entries {
			if e.mock == nil || !integrations.OwnedByOpenTest(mockDb, e.mock) {
				continue
			}
			if candEligible != nil && !candEligible(e.mock) {
				continue
			}
			sl := entrySlots(e)
			if len(sl) != len(live.Slots) {
				continue
			}
			okS, sum := genericMarkedRowUnmarkedSlotsAllowedWithRPM(e.mock, nil, nil, sl, live.Slots, baseOpts)
			if !okS {
				continue
			}
			cands = append(cands, mocknoise.MaskedCandidate{
				Index:         i,
				Summary:       sum,
				IsOpenTestOwn: true,
				AlreadyUsed:   integrations.IsRecordingUsed(mockDb, e.mock),
			})
		}
		dec := mocknoise.DecideMaskedRequestCandidates(cands, true)
		if dec.ChosenIndex >= 0 && dec.ChosenIndex < len(entries) {
			return true, entries[dec.ChosenIndex].mock
		}
		return true, nil
	}

	root := unwrapGenericRootDB(mockDb)
	if root == nil {
		root = mockDb
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(root)
	var cands []mocknoise.MaskedCandidate
	anyInCur := false
	inCurCount := 0
	for i, e := range entries {
		if e.mock == nil {
			continue
		}
		inCur := false
		if hasP && schedP != nil && curP >= 0 {
			if rp, placed := integrations.RecordingPauseIndex(schedP, e.mock); placed && rp == curP {
				inCur = true
			}
		}
		if !shIdx.allSameAnswer {
			if inCurCount >= 2 {
				break
			}
			if !inCur && len(cands) >= 2 {
				continue
			}
		}
		if candEligible != nil && !candEligible(e.mock) {
			continue
		}
		sl := entrySlots(e)
		if len(sl) != len(live.Slots) {
			continue
		}
		okS, sum := genericMarkedRowUnmarkedSlotsAllowedWithRPM(e.mock, nil, nil, sl, live.Slots, baseOpts)
		if !okS {
			continue
		}
		if inCur {
			anyInCur = true
			inCurCount++
		}
		ansKey := ""
		if shIdx.allSameAnswer {
			ansKey = "same"
		} else {
			ansKey = strconv.Itoa(i)
		}
		cands = append(cands, mocknoise.MaskedCandidate{
			Index:          i,
			Summary:        sum,
			IsPresentPause: inCur,
			AlreadyUsed:    integrations.IsRecordingUsed(mockDb, e.mock) || isOutsideServedOnDB(mockDb, e.mock),
			AnswerKey:      ansKey,
		})
	}
	if !anyInCur && !shIdx.allSameAnswer && len(entries) >= 2 {
		// All-masked shape with multiple differing recorded answers and zero
		// recordings in the present pause: never serve a lone startup/earlier
		// recording to live callers.
		return true, nil
	}
	dec := mocknoise.DecideMaskedRequestCandidates(cands, false)
	switch dec.Kind {
	case mocknoise.MaskedDecisionUniqueClear, mocknoise.MaskedDecisionBetweenPauseNext, mocknoise.MaskedDecisionBetweenSingleOrSameAnswer:
		if dec.ChosenIndex >= 0 && dec.ChosenIndex < len(entries) {
			return true, entries[dec.ChosenIndex].mock
		}
	case mocknoise.MaskedDecisionClearSet:
		if len(dec.MatchingIndices) > 0 && dec.MatchingIndices[0] >= 0 && dec.MatchingIndices[0] < len(entries) {
			return true, entries[dec.MatchingIndices[0]].mock
		}
	}
	return true, nil
}

func genericMarkedReadBatchExactKey(liveRaw []byte, loginHash uint64, qOpts integrations.ShapeBucketQueryOpts) [32]byte {
	h := sha256.New()
	var meta [20]byte
	binary.LittleEndian.PutUint64(meta[0:8], loginHash)
	binary.LittleEndian.PutUint32(meta[8:12], uint32(qOpts.CurPause))
	if qOpts.HasCurPause {
		meta[12] = 1
	}
	if qOpts.PresentPauseOnly {
		meta[13] = 1
	}
	_, _ = h.Write(meta[:])
	_, _ = h.Write(liveRaw)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func matchGenericMarkedReads(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	live GenericShapeBucketLive,
	qOpts integrations.ShapeBucketQueryOpts,
	marked []sharedMarkedReadEntry,
	allMocks []*models.Mock,
	baseOpts dynamicval.Options,
	viewTag string,
	candEligible func(*models.Mock) bool,
	inOpenTest bool,
	refused map[any]struct{},
) *models.Mock {
	if len(marked) == 0 || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	echo, echoEp, _, _ := getGenericDynamicEcho(mockDb)
	var markedPool *sharedMarkedReadPool
	if echo != nil && len(allMocks) > 0 {
		markedPool = echo.getOrBuildSharedMarkedReads(ctx, mockDb, echoEp, allMocks)
	}
	if markedPool != nil && len(live.Slots) > 0 && len(live.Slots) <= 64 && (!live.IsTDS || !strings.Contains(live.ShapeKey, ":in:")) {
		if shIdx := markedPool.byShapeIdx[live.ShapeKey]; shIdx != nil {
			bySh := markedPool.byShape[live.ShapeKey]
			if len(shIdx.groups) == 0 && len(shIdx.unindexed) > 16 && len(markedPool.unparsed) == 0 {
				// All-masked shape (>16 recordings with zero clear slots):
				// apply mocknoise.DecideMaskedRequestCandidates (Rule d) in O(1)
				// instead of scanning thousands of recordings per caller.
				allMaskedDecided, allMaskedPick := decideAllMaskedGenericShapeRuleD(
					mockDb, bySh, shIdx, live, qOpts, baseOpts, candEligible, inOpenTest,
				)
				if allMaskedDecided {
					return allMaskedPick
				}
			}
			narrowed := shIdx.lookup(bySh, live.Slots)
			if len(markedPool.unparsed) == 0 {
				marked = narrowed
			} else if len(narrowed) == 0 {
				marked = markedPool.unparsed[:len(markedPool.unparsed):len(markedPool.unparsed)]
			} else {
				merged := make([]sharedMarkedReadEntry, 0, len(narrowed)+len(markedPool.unparsed))
				i, j := 0, 0
				for i < len(narrowed) && j < len(markedPool.unparsed) {
					if earlierRecordedGeneric(narrowed[i].mock, markedPool.unparsed[j].mock) {
						merged = append(merged, narrowed[i])
						i++
					} else {
						merged = append(merged, markedPool.unparsed[j])
						j++
					}
				}
				merged = append(merged, narrowed[i:]...)
				merged = append(merged, markedPool.unparsed[j:]...)
				marked = merged
			}
			if len(marked) == 0 {
				return nil
			}
		}
	}
	var poolCache *outsideRuleAPoolMetaCache
	sentReq := newSentRequest(reqBuff)
	var liveFilterSlots []outsideReadFilterSlot
	var livePrep *preparedGenericPayload
	if live.IsTDS {
		liveFilterSlots = extractOutsideReadFilterSlots(liveRaw)
	} else {
		livePrep = getOrPrepareLivePayload(ctx, liveRaw)
	}

	if len(marked) <= genericShapeBucketBigShapeThreshold {
		for i, entry := range marked {
			if i&31 == 0 && ctx != nil && ctx.Err() != nil {
				return nil
			}
			if matchOneGenericMarkedRead(ctx, mockDb, echo, echoEp, entry, sentReq, liveRaw, live, liveFilterSlots, livePrep, nil, qOpts, allMocks, &poolCache, baseOpts, candEligible, inOpenTest) {
				return entry.mock
			}
		}
		return nil
	}

	entryByMock := make(map[*models.Mock]sharedMarkedReadEntry, len(marked))
	for _, e := range marked {
		if e.mock != nil {
			entryByMock[e.mock] = e
		}
	}
	var exactKey [32]byte
	if len(refused) == 0 && len(liveRaw) > 0 {
		exactKey = genericMarkedReadBatchExactKey(liveRaw, live.LoginHash, qOpts)
	}
	var firstFit atomic.Pointer[models.Mock]
	streamFn := func(sctx context.Context, visit func(*models.Mock) bool) error {
		genericMarkedReadBatchedPasses.Add(1)
		for i, entry := range marked {
			if i&31 == 0 && sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			m := entry.mock
			if m == nil {
				continue
			}
			if !visit(m) {
				return nil
			}
		}
		return nil
	}
	matchFn := func(m *models.Mock) bool {
		if firstFit.Load() != nil {
			return false
		}
		entry, ok := entryByMock[m]
		if !ok {
			entry = sharedMarkedReadEntry{mock: m}
		}
		if matchOneGenericMarkedRead(ctx, mockDb, echo, echoEp, entry, sentReq, liveRaw, live, liveFilterSlots, livePrep, nil, qOpts, allMocks, &poolCache, baseOpts, candEligible, inOpenTest) &&
			genericFinalMayServe(mockDb, m, reqBuff, allMocks) {
			firstFit.CompareAndSwap(nil, m)
			return true
		}
		return false
	}
	res, err := integrations.RunShapeBucketBatchedFallback(
		ctx, mockDb, models.GENERIC, live.ShapeKey, viewTag+":marked", exactKey,
		qOpts.Now, qOpts.AppZone, nil, streamFn, matchFn,
	)
	if err != nil || len(res.CandidateNames) == 0 {
		return nil
	}
	wantName := res.CandidateNames[0]
	if w := firstFit.Load(); w != nil && w.Name == wantName {
		return w
	}
	for _, entry := range marked {
		if entry.mock != nil && entry.mock.Name == wantName {
			return entry.mock
		}
	}
	return nil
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
		sum := sha256.Sum256(liveRaw)
		extraKey = viewTag + ":" + hex.EncodeToString(sum[:16])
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
	liveHasDate := genericLiveHasDateSlot(live.Slots)
	res, _, err := integrations.RunShapeBucketSharedFallbackWithOpts[*models.Mock](
		ctx, mockDb, models.GENERIC, live.ShapeKey, live.Slots, qOpts.Now, qOpts.AppZone, fbOpts, nil,
		func(fctx context.Context) (*models.Mock, error) {
			var poolCache *outsideRuleAPoolMetaCache
			var firstFit *models.Mock
			var scanHookRaw []byte
			var scanHookOK bool
			if hasPayloadHook() && live.IsTDS && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
				scanHookRaw, scanHookOK = applyGenericPayloadHook(liveRaw)
			}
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
				if genericMockHasRequestMask(cand) {
					continue
				}
				if recRaw, okR := mockRecordedRawBounded(cand); okR && len(liveRaw) > 0 && len(recRaw) == len(liveRaw) && string(recRaw) == string(liveRaw) {
					return cand, nil
				}
				if firstFit != nil {
					continue
				}
				if liveHasDate && genericCandidateDateMismatchesClock(fctx, cand, live, qOpts, baseOpts) {
					continue
				}
				candOpts := baseOpts
				candOpts.RecordedAt = cand.Spec.ReqTimestampMock
				if candOpts.AppZone == nil {
					candOpts.AppZone = qOpts.AppZone
				}
				if outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true, false, true, scanHookRaw, scanHookOK) &&
					genericFinalMayServe(mockDb, cand, reqBuff, allMocks) {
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
	if shapeBucketFastPathBypassed() || genericShapeBucketEntryDisabled(mockDb) || genericShapeBucketRAMTooSmall(mockDb, len(poolA)+len(poolB)) {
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
	beforeFirst := genericBeforeFirstTest(mockDb)
	allowBeforeFirstTDS := beforeFirst && live.IsTDS
	if beforeFirst && !allowBeforeFirstTDS {
		return false, nil
	}
	if beforeFirst {
		// App-start fast lookup may find an eligible recording in O(1),
		// but must never refuse by itself before the first test fires.
		defer func() {
			if handled && chosen == nil {
				handled = false
			}
		}()
	}
	refuseOrFallthrough := func() (bool, *models.Mock) {
		if beforeFirst {
			return false, nil
		}
		return true, nil
	}
	qOpts := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, false)
	qOpts.RefuseUnclear = genericRefuseUnclearMode(mockDb, live, liveRaw)
	sentReq := newSentRequest(reqBuff)
	handshakeBySig := make(map[genericReqPayloadSig]bool, 4)
	sawNonOwnedSkip := false
	candEligible := func(cand *models.Mock) bool {
		if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
			sawNonOwnedSkip = true
			return false
		}
		if cache != nil && cache.isDeleted(cand.Name) {
			sawNonOwnedSkip = true
			return false
		}
		if !appStartCutoff.IsZero() && !isBeforeAppStartCutoff(cand, appStartCutoff) {
			sawNonOwnedSkip = true
			return false
		}
		if skipOwned && !genericBeforeFirstTest(mockDb) && outsideMockOwnedByTestWithHandshakeCache(mockDb, cand, handshakeBySig) {
			return false
		}
		if !live.IsTDS && !genericBeforeFirstTest(mockDb) && genericMockInFuturePause(mockDb, cand) {
			sawNonOwnedSkip = true
			return false
		}
		return true
	}

	var gapAppMade *genericShapeAppMadeInfo
	var gapAppMadeLoaded bool
	var knownRecUUID, exactRefusable bool
	strictPIIPool := !live.IsTDS && getOrDetectGenericPoolStrictPIIMask(mockDb, allMocks) != 0
	ensureGapAppMade := func() {
		if gapAppMadeLoaded {
			return
		}
		gapAppMadeLoaded = true
		if hasUUID {
			if len(allMocks) > genericShapeBucketBigShapeThreshold && genericPoolPredominantlyRequestMasked(allMocks) {
				if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
					if mp := echo.getOrBuildSharedMarkedReads(ctx, mockDb, echoEp, allMocks); mp != nil {
						if si := mp.byShapeIdx[live.ShapeKey]; si != nil {
							gapAppMade = si.appMade
							if keepDb, curKey, hasKey := genericAppMadeCacheKey(mockDb); keepDb != nil && hasKey && curKey != 0 && integrations.KeptGeneration(curKey) {
								if v, kept := integrations.Keep(keepDb, genericAppMadeCacheSlot{}, func() any {
									return &genericAppMadeCacheState{}
								}); kept {
									if st, _ := v.(*genericAppMadeCacheState); st != nil {
										func() {
											st.mu.Lock()
											defer st.mu.Unlock()
											if st.builtKey != curKey {
												st.builtKey = curKey
												st.byShape = make(map[string]*genericShapeAppMadeInfo, 8)
												st.building = nil
											}
											if st.byShape != nil {
												st.byShape[live.ShapeKey] = gapAppMade
											}
										}()
									}
								}
							}
						}
					}
				}
			}
			if gapAppMade == nil {
				gapAppMade = getOrBuildGenericShapeAppMadeInfo(mockDb, live.ShapeKey, poolA, poolB)
			}
			if gapAppMade == nil && live.IsTDS && len(allMocks) > 0 {
				gapAppMade = getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, live.ShapeKey, allMocks)
			}
		}
		knownRecUUID, exactRefusable = genericReadExactRefusable(live, hasUUID, baseOpts, gapAppMade)
	}
	if !strictPIIPool {
		ensureGapAppMade()
	}
	if len(allMocks) > 0 && (!beforeFirst || allowBeforeFirstTDS) && (!genericPoolPredominantlyRequestMasked(allMocks) || strictPIIPool) {
		allowLaterPause := live.IsTDS && (!beforeFirst || appStartCutoff.IsZero()) && sitePrefix != "gap_filt" && !integrations.MockReplaySession(mockDb)
		liveHasDate := genericLiveHasDateSlot(live.Slots)
		hasLiveReqIDSlot := func(am *genericShapeAppMadeInfo) bool {
			for _, sl := range live.Slots {
				if !sl.IsNullOrAbsent && am.hasField(sl.FieldName) {
					return true
				}
			}
			return false
		}
		liveHasReqIDSlot := hasLiveReqIDSlot(gapAppMade)
		curPause, sched, hasSched := integrations.CurrentPauseIndex(unwrapGenericBaseDB(mockDb))
		evalGapCands := func(cands []*models.Mock, allowOwnedTDS bool, ruleAPool []*models.Mock) (presentCands, earlierCands, laterCands, ownedCands []*models.Mock, sawFutureOnly bool) {
			var poolCache *outsideRuleAPoolMetaCache
			for _, cand := range cands {
				if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
					continue
				}
				if cache != nil && cache.isDeleted(cand.Name) {
					continue
				}
				if !appStartCutoff.IsZero() && !isBeforeAppStartCutoff(cand, appStartCutoff) {
					continue
				}
				isOwned := skipOwned && !beforeFirst && outsideMockOwnedByTestWithHandshakeCache(mockDb, cand, handshakeBySig)
				if isOwned && (!allowOwnedTDS || !liveHasReqIDSlot) {
					continue
				}
				if !isOwned && allowLaterPause && !genericOutsideMockBelongsToNoTest(mockDb, cand) {
					if !allowOwnedTDS || !liveHasReqIDSlot {
						continue
					}
					isOwned = true
				}
				if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
					continue
				}
				candOpts := baseOpts
				candOpts.RecordedAt = cand.Spec.ReqTimestampMock
				if candOpts.AppZone == nil {
					candOpts.AppZone = qOpts.AppZone
				}
				if !outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, ruleAPool, &poolCache, candOpts, true) {
					continue
				}
				if !genericFinalMayServe(mockDb, cand, reqBuff, ruleAPool) {
					continue
				}
				if isOwned {
					ownedCands = append(ownedCands, cand)
				} else if isMockInPresentPause(cand, curPause, sched, hasSched) {
					presentCands = append(presentCands, cand)
				} else if genericMockInFuturePause(mockDb, cand) {
					if allowLaterPause {
						laterCands = append(laterCands, cand)
					} else {
						sawFutureOnly = true
					}
				} else {
					earlierCands = append(earlierCands, cand)
				}
			}
			return presentCands, earlierCands, laterCands, ownedCands, sawFutureOnly
		}
		bkCands, hitPrimary, provedMiss, bkNoExtraMarked := tryGenericBodyKeyPrimaryReadCandidates(ctx, nil, mockDb, sitePrefix+":bk", allMocks, reqBuff, cache, nil)
		var presentCands, earlierCands, laterCands, ownedCands []*models.Mock
		sawFuturePauseOnly := false
		if hitPrimary && len(bkCands) > 0 {
			presentCands, earlierCands, laterCands, ownedCands, sawFuturePauseOnly = evalGapCands(bkCands, allowLaterPause, allMocks)
		}
		if allowLaterPause && len(presentCands) == 0 && len(earlierCands) == 0 && len(laterCands) == 0 && len(ownedCands) == 0 {
			allCands, allHit, allProvedMiss, allN := tryGenericBodyKeyTDSAllRecordedReadCandidates(ctx, nil, mockDb, reqBuff, cache, nil, allMocks)
			if allHit && len(allCands) > 0 {
				if hasUUID && !liveHasReqIDSlot {
					if allAM := getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, live.ShapeKey, allMocks); allAM != nil {
						gapAppMade = allAM
						liveHasReqIDSlot = hasLiveReqIDSlot(gapAppMade)
						knownRecUUID, exactRefusable = genericReadExactRefusable(live, hasUUID, baseOpts, gapAppMade)
					}
				}
				ruleAPool := allMocks
				if len(allCands) > 0 {
					ruleAPool = make([]*models.Mock, 0, len(allMocks)+len(allCands))
					ruleAPool = append(ruleAPool, allMocks...)
					ruleAPool = append(ruleAPool, allCands...)
				}
				presentCands, earlierCands, laterCands, ownedCands, sawFuturePauseOnly = evalGapCands(allCands, true, ruleAPool)
			} else if allProvedMiss && allN > genericShapeBucketBigShapeThreshold {
				provedMiss = true
			}
		}
		for _, tier := range [][]*models.Mock{presentCands, earlierCands, laterCands, ownedCands} {
			if len(tier) == 0 {
				continue
			}
			if beforeFirst && len(tier) >= 2 {
				firstResp := tier[0].Spec.GenericResponses
				differs := false
				for _, tm := range tier[1:] {
					if !sameGenericResponses(firstResp, tm.Spec.GenericResponses) {
						differs = true
						break
					}
				}
				if differs {
					return false, nil
				}
			}
			isUsed := func(m *models.Mock) bool {
				return m != nil && cache != nil && cache.isUsed(m.Name)
			}
			won, claimed := pickGenericPollReadCandidate(mockDb, tier, isUsed)
			if won != nil {
				if claimed && (!live.IsTDS || (!genericMockInFuturePause(mockDb, won) && !outsideMockOwnedByTestWithHandshakeCache(mockDb, won, handshakeBySig))) {
					markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, won)
					if cache != nil {
						cache.markUsed(won.Name)
					}
				}
				return true, won
			}
		}
		if !beforeFirst && !live.IsTDS && len(presentCands) == 0 && len(earlierCands) == 0 && len(laterCands) == 0 && len(ownedCands) == 0 {
			if sawFuturePauseOnly && (bkNoExtraMarked || len(getOrBuildGenericMarkedReadList(ctx, mockDb, live.ShapeKey, allMocks)) == 0) {
				return refuseOrFallthrough()
			}
			if hitPrimary && bkNoExtraMarked && genericLiveReadHasKnownRecordedFilterUUID(mockDb, liveRaw, baseOpts) {
				return refuseOrFallthrough()
			}
		}
		if !beforeFirst && !hitPrimary && provedMiss && len(allMocks) > genericShapeBucketBigShapeThreshold {
			ensureGapAppMade()
			canRefuse := hasUUID && exactRefusable && !knownRecUUID
			if !canRefuse && live.IsTDS {
				canRefuse = genericTDSListUUIDsCanFastRefuse(mockDb, liveRaw, baseOpts, gapAppMade)
			}
			if canRefuse && (bkNoExtraMarked || len(getOrBuildGenericMarkedReadList(ctx, mockDb, live.ShapeKey, allMocks)) == 0) {
				return refuseOrFallthrough()
			}
		}
	}
	ensureGapAppMade()
	bigExact := false
	var marked []sharedMarkedReadEntry
	markedLoaded := false
	getMarked := func() []sharedMarkedReadEntry {
		if !markedLoaded {
			markedLoaded = true
			marked = getOrBuildGenericMarkedReadList(ctx, mockDb, live.ShapeKey, allMocks)
		}
		return marked
	}
	markedChecked := false
	tryMarked := func(tag string) *models.Mock {
		if markedChecked {
			return nil
		}
		mList := getMarked()
		if len(mList) == 0 {
			return nil
		}
		markedChecked = true
		return matchGenericMarkedReads(ctx, mockDb, reqBuff, liveRaw, live, qOpts, mList, allMocks, baseOpts, tag, candEligible, false, refused)
	}
	// Fast O(1) hooked lookup for request-masked MS-TDS reads across RAM and
	// evicted disk pauses (covers all-masked shapes like WHERE email = @p1 as
	// well as masked+UUID shapes without falling into Rule D refusal or scans).
	if wonHook := tryGenericTDSHookedShapeBucketRead(
		ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, refused, baseOpts, gapAppMade,
		candEligible, false, !beforeFirst && sitePrefix != "gap_filt" && !integrations.MockReplaySession(mockDb),
	); wonHook != nil {
		return true, wonHook
	}
	// Step 1: exact-UUID / standard safe-slot view (UUIDSafeInView=true when
	// looking up a recorded UUID, false otherwise). Per-place request-masked
	// recordings carrying a clear entity ID live directly in this ONE primary
	// index; all-masked recordings (0 clear slots) fall back lazily via tryMarked.
	exactTag := formatGenericShapeBucketViewTag(sitePrefix+":exact", false, poolA, poolB)
	if idxExact, okIdx := getOrBuildGenericShapeBucketIndexModeWithAppMade(ctx, mockDb, exactTag, live, hasUUID, gapAppMade, nil, poolA, poolB); okIdx && (idxExact.NumRecs > 0 || len(getMarked()) > 0) {
		if idxExact.NumRecs == 0 {
			if won := tryMarked(sitePrefix + ":exact"); won != nil {
				return true, won
			}
			if exactRefusable {
				return refuseOrFallthrough()
			}
		} else {
			bigExact = idxExact.NumRecs > genericShapeBucketBigShapeThreshold && !beforeFirst
			exactQuerySlots := live.Slots
			if hasUUID && live.IsTDS {
				exactQuerySlots = applyGenericAppMadeUnsafeSlots(live.Slots, gapAppMade)
			}
			resExact := idxExact.Query(exactQuerySlots, qOpts)
			exactSlots := exactQuerySlots
			var provenWD []bool
			if resExact.NeverRecorded {
				if won := tryMarked(sitePrefix + ":exact"); won != nil {
					return true, won
				}
				resExact, exactSlots, provenWD = genericRetryReadWithProvenWeekday(ctx, mockDb, idxExact, resExact, live, qOpts, poolA, poolB)
			}
			noteGenericShapeBucketQuery(ctx, sitePrefix+"_exact", live, resExact)
			if resExact.UseSlowPath || idxExact.HasVariableArity || resExact.UUIDPositionDroppedForSize {
				if bigExact {
					return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":exact_fb", candEligible)
				}
			} else {
				if resExact.NeverRecorded {
					if exactRefusable {
						return true, nil
					}
					// For TDS reads with a new UUID, baseline answers 200/200; fall
					// through to the UUID-wildcard view below instead of refusing.
				} else if resExact.GiantBucket {
					skipGiant := false
					if skipOwned && !beforeFirst && len(refused) == 0 && appStartCutoff.IsZero() {
						if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil && echo.isOwnedBucketEmpty(mockDb, echoEp, resExact.BucketSig) {
							skipGiant = true
						}
					}
					var won *models.Mock
					var refuseBad, winEnded bool
					if !skipGiant {
						sawNonOwnedSkip = false
						won, refuseBad, winEnded = tryGenericShapeBucketClaimTDSRead(
							ctx, mockDb, reqBuff, liveRaw, live, exactSlots, provenWD, idxExact, resExact, qOpts,
							allMocks, refused, baseOpts, hasUUID, false, candEligible,
						)
						if won == nil && !refuseBad && !winEnded && skipOwned && !beforeFirst && !sawNonOwnedSkip && len(refused) == 0 && appStartCutoff.IsZero() {
							if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
								echo.setOwnedBucketEmpty(mockDb, echoEp, resExact.BucketSig)
							}
						}
					}
					if won != nil {
						return true, won
					}
					if winEnded && exactRefusable {
						if wonM := tryMarked(sitePrefix + ":exact"); wonM != nil {
							return true, wonM
						}
						if bigExact {
							return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":exact_winend", candEligible)
						}
						return false, nil
					}
					if wonM := tryMarked(sitePrefix + ":exact"); wonM != nil {
						return true, wonM
					}
					if refuseBad {
						return refuseOrFallthrough()
					}
					if bigExact && !skipOwned && exactRefusable {
						return refuseOrFallthrough()
					}
				} else if len(resExact.Candidates) > 0 {
					var byName map[string]int
					var poolCache *outsideRuleAPoolMetaCache
					liveHasDate := genericLiveHasDateSlot(live.Slots)
					sawRuleAFail := false
					sawOtherSkip := false
					allowLaterPause := live.IsTDS && (!beforeFirst || (allowBeforeFirstTDS && appStartCutoff.IsZero())) && sitePrefix != "gap_filt" && !integrations.MockReplaySession(mockDb)
					tierCands := genericPartitionCandsByPauseTier(mockDb, idxExact, resExact.Candidates, allowLaterPause)
					var pollEligible []*models.Mock
					var gapHookRaw []byte
					var gapHookOK bool
					if hasPayloadHook() && live.IsTDS && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
						gapHookRaw, gapHookOK = applyGenericPayloadHook(liveRaw)
					}
					for tierIdx, tier := range tierCands {
						if len(tier) == 0 {
							continue
						}
						var diskByName map[string]*models.Mock
						if allowLaterPause {
							diskByName = genericResolveMissingCandsByName(ctx, mockDb, allMocks, &byName, idxExact, tier)
						}
						for _, ri := range tier {
							name := idxExact.RecName(ri)
							var cand *models.Mock
							if pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, name); pos >= 0 {
								cand = allMocks[pos]
							} else if diskByName != nil {
								cand = diskByName[name]
							}
							if cand == nil {
								sawOtherSkip = true
								continue
							}
							if !candEligible(cand) {
								sawOtherSkip = true
								continue
							}
							if allowLaterPause && !genericOutsideMockBelongsToNoTest(mockDb, cand) {
								sawOtherSkip = true
								continue
							}
							noteGenericCandidateVisitForTest()
							if !genericReadCandidateSafeSlotsMatchWithAppMade(mockDb, cand, live, hasUUID, provenWD, gapAppMade, baseOpts.IsKnownRecordedValue) {
								sawOtherSkip = true
								continue
							}
							if genericMockHasRequestMask(cand) && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
								sawRuleAFail = true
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
							if !outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true, false, true, gapHookRaw, gapHookOK) {
								sawRuleAFail = true
								continue
							}
							if !genericFinalMayServe(mockDb, cand, reqBuff, allMocks) {
								sawRuleAFail = true
								continue
							}
							if idxExact.AllAnswersEqual || tierIdx == 2 {
								return true, cand
							}
							pollEligible = append(pollEligible, cand)
						}
						if len(pollEligible) > 0 {
							break
						}
					}
					if len(pollEligible) > 0 {
						isUsed := func(m *models.Mock) bool {
							return m != nil && cache != nil && cache.isUsed(m.Name)
						}
						won, claimed := pickGenericPollReadCandidate(mockDb, pollEligible, isUsed)
						if won != nil {
							if claimed && (!live.IsTDS || !genericMockInFuturePause(mockDb, won)) {
								markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, won)
								if cache != nil {
									cache.markUsed(won.Name)
								}
							}
							return true, won
						}
					}
					if sawRuleAFail && !sawOtherSkip {
						return refuseOrFallthrough()
					}
					if wonM := tryMarked(sitePrefix + ":exact"); wonM != nil {
						return true, wonM
					}
					if bigExact && !skipOwned && exactRefusable {
						return refuseOrFallthrough()
					}
				} else {
					if wonM := tryMarked(sitePrefix + ":exact"); wonM != nil {
						return true, wonM
					}
					if bigExact && exactRefusable {
						return refuseOrFallthrough()
					}
				}
			}
		}
	} else if !okIdx && !beforeFirst && len(allMocks) > genericShapeBucketBigShapeThreshold && (ctx == nil || ctx.Err() == nil) {
		return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":exact_trunc", candEligible)
	}

	// Step 2: UUID-wildcard view (UUIDSafeInView=false) ONLY for new-UUID TDS
	// reads.
	if exactRefusable {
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
		if okWild && len(getMarked()) > 0 {
			if wonM := tryMarked(sitePrefix + ":wild"); wonM != nil {
				return true, wonM
			}
			return true, nil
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
		if wonM := tryMarked(sitePrefix + ":wild"); wonM != nil {
			return true, wonM
		}
		return refuseOrFallthrough()
	}
	if !resWild.GiantBucket {
		if len(resWild.Candidates) > 0 {
			var byName map[string]int
			var poolCache *outsideRuleAPoolMetaCache
			liveHasDate := genericLiveHasDateSlot(live.Slots)
			allowLaterPause := live.IsTDS && !beforeFirst && sitePrefix != "gap_filt" && !integrations.MockReplaySession(mockDb)
			tierCands := genericPartitionCandsByPauseTier(mockDb, idxWild, resWild.Candidates, allowLaterPause)
			var pollEligible []*models.Mock
			for _, tier := range tierCands {
				if len(tier) == 0 {
					continue
				}
				var diskByName map[string]*models.Mock
				if allowLaterPause {
					diskByName = genericResolveMissingCandsByName(ctx, mockDb, allMocks, &byName, idxWild, tier)
				}
				for _, ri := range tier {
					name := idxWild.RecName(ri)
					var cand *models.Mock
					if pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, name); pos >= 0 {
						cand = allMocks[pos]
					} else if diskByName != nil {
						cand = diskByName[name]
					}
					if cand == nil || !candEligible(cand) {
						continue
					}
					if !genericReadCandidateSafeSlotsMatch(mockDb, idxWild, cand, live, false, nil) {
						continue
					}
					if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
						continue
					}
					candOpts := baseOpts
					candOpts.RecordedAt = cand.Spec.ReqTimestampMock
					if candOpts.AppZone == nil {
						candOpts.AppZone = qOpts.AppZone
					}
					if !outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true) {
						continue
					}
					if !genericFinalMayServe(mockDb, cand, reqBuff, allMocks) {
						continue
					}
					pollEligible = append(pollEligible, cand)
				}
				if len(pollEligible) > 0 {
					break
				}
			}
			if len(pollEligible) > 0 {
				isUsed := func(m *models.Mock) bool {
					return m != nil && cache != nil && cache.isUsed(m.Name)
				}
				won, claimed := pickGenericPollReadCandidate(mockDb, pollEligible, isUsed)
				if won != nil {
					if claimed && (!live.IsTDS || !genericMockInFuturePause(mockDb, won)) {
						markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, won)
						if cache != nil {
							cache.markUsed(won.Name)
						}
					}
					return true, won
				}
			}
		}
		if wonM := tryMarked(sitePrefix + ":wild"); wonM != nil {
			return true, wonM
		}
		if bigWild {
			return true, nil
		}
		return false, nil
	}
	won, refuseBad, winEnded := tryGenericShapeBucketClaimTDSRead(
		ctx, mockDb, reqBuff, liveRaw, live, live.Slots, nil, idxWild, resWild, qOpts,
		allMocks, refused, baseOpts, false, false, candEligible,
	)
	if won != nil {
		return true, won
	}
	if winEnded {
		if wonM := tryMarked(sitePrefix + ":wild"); wonM != nil {
			return true, wonM
		}
		if bigWild {
			return tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, sitePrefix+":wild_winend", candEligible)
		}
		return false, nil
	}
	if wonM := tryMarked(sitePrefix + ":wild"); wonM != nil {
		return true, wonM
	}
	if refuseBad {
		return true, nil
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
	var openAppMade *genericShapeAppMadeInfo
	var openAppMadeLoaded bool
	var knownRecUUID, exactRefusable bool
	strictPIIOpen := !live.IsTDS && getOrDetectGenericPoolStrictPIIMask(mockDb, bgUnf) != 0
	ensureOpenAppMade := func() {
		if openAppMadeLoaded {
			return
		}
		openAppMadeLoaded = true
		if hasUUID {
			openAppMade = getOrBuildGenericShapeAppMadeInfo(mockDb, live.ShapeKey, bgUnf, nil)
			if openAppMade == nil && live.IsTDS && len(bgUnf) > 0 {
				openAppMade = getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, live.ShapeKey, bgUnf)
			}
		}
		knownRecUUID, exactRefusable = genericReadExactRefusable(live, hasUUID, baseOpts, openAppMade)
	}
	if !strictPIIOpen {
		ensureOpenAppMade()
	}
	qOptsAll := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, false)
	qOptsAll.RefuseUnclear = genericRefuseUnclearMode(mockDb, live, liveRaw)

	openEligible := func(cand *models.Mock) bool {
		if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
			return false
		}
		if outsideMockOwnedByTest(mockDb, cand) || (!live.IsTDS && genericMockInFuturePause(mockDb, cand)) {
			return false
		}
		return integrations.InBackground(mockDb, cand.Name) || genericOutsideMockBelongsToNoTest(mockDb, cand)
	}
	var marked []sharedMarkedReadEntry
	markedLoaded := false
	getMarked := func() []sharedMarkedReadEntry {
		if !markedLoaded {
			markedLoaded = true
			marked = getOrBuildGenericMarkedReadList(ctx, mockDb, live.ShapeKey, bgUnf)
		}
		return marked
	}
	markedChecked := false
	tryMarked := func(tag string, qOptsUse integrations.ShapeBucketQueryOpts) *models.Mock {
		if markedChecked {
			return nil
		}
		mList := getMarked()
		if len(mList) == 0 {
			return nil
		}
		markedChecked = true
		return matchGenericMarkedReads(ctx, mockDb, reqBuff, liveRaw, live, qOptsUse, mList, allMocks, baseOpts, tag, openEligible, true, refused)
	}
	copyResp := func(m *models.Mock) []models.Payload {
		out := make([]models.Payload, len(m.Spec.GenericResponses))
		copy(out, m.Spec.GenericResponses)
		return out
	}

	if !live.IsTDS && len(bgUnf) > 0 {
		bkCands, hitPrimary, provedMiss, bkNoExtraMarked := tryGenericBodyKeyPrimaryReadCandidates(ctx, nil, mockDb, "open_gen_bk", bgUnf, reqBuff, nil, nil)
		if hitPrimary && len(bkCands) > 0 {
			sentReq := newSentRequest(reqBuff)
			liveHasDate := genericLiveHasDateSlot(live.Slots)
			var poolCache *outsideRuleAPoolMetaCache
			var presentCands []*models.Mock
			var earlierCands []*models.Mock
			sawFuturePauseOnly := false
			curPause, sched, hasSched := integrations.CurrentPauseIndex(unwrapGenericBaseDB(mockDb))
			for _, cand := range bkCands {
				if !openEligible(cand) {
					if cand != nil && len(cand.Spec.GenericResponses) > 0 && !isRefusedMock(refused, cand) &&
						!outsideMockOwnedByTest(mockDb, cand) && genericMockInFuturePause(mockDb, cand) &&
						(integrations.InBackground(mockDb, cand.Name) || genericOutsideMockBelongsToNoTest(mockDb, cand)) {
						candOpts := baseOpts
						candOpts.RecordedAt = cand.Spec.ReqTimestampMock
						if candOpts.AppZone == nil {
							candOpts.AppZone = qOptsAll.AppZone
						}
						if (!liveHasDate || !genericCandidateDateMismatchesClock(ctx, cand, live, qOptsAll, baseOpts)) &&
							outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, bkCands, &poolCache, candOpts, true) {
							sawFuturePauseOnly = true
						}
					}
					continue
				}
				if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOptsAll, baseOpts) {
					continue
				}
				candOpts := baseOpts
				candOpts.RecordedAt = cand.Spec.ReqTimestampMock
				if candOpts.AppZone == nil {
					candOpts.AppZone = qOptsAll.AppZone
				}
				if !outsideRuleACandidateAllowed(mockDb, cand, sentReq, liveRaw, bkCands, &poolCache, candOpts, true) {
					continue
				}
				if !genericFinalMayServe(mockDb, cand, reqBuff, bgUnf) {
					continue
				}
				if isMockInPresentPause(cand, curPause, sched, hasSched) {
					presentCands = append(presentCands, cand)
				} else {
					earlierCands = append(earlierCands, cand)
				}
			}
			for _, tier := range [][]*models.Mock{presentCands, earlierCands} {
				if len(tier) == 0 {
					continue
				}
				won, claimed := pickGenericPollReadCandidate(mockDb, tier, nil)
				if won != nil {
					if claimed {
						markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, won)
					}
					return true, copyResp(won), won, live.ShapeKey
				}
			}
			if len(presentCands) == 0 && len(earlierCands) == 0 {
				if sawFuturePauseOnly && (bkNoExtraMarked || len(getMarked()) == 0) {
					return true, nil, nil, live.ShapeKey
				}
				if bkNoExtraMarked && genericLiveReadHasKnownRecordedFilterUUID(mockDb, liveRaw, baseOpts) {
					return true, nil, nil, live.ShapeKey
				}
			}
		} else if provedMiss && len(bgUnf) > genericShapeBucketBigShapeThreshold {
			ensureOpenAppMade()
			if hasUUID && exactRefusable && !knownRecUUID && (bkNoExtraMarked || len(getMarked()) == 0) {
				return true, nil, nil, live.ShapeKey
			}
		}
	}
	ensureOpenAppMade()
	// Keep marked-read pool lazy so clear-ID masked reads served by the primary
	// ShapeBucketIndex never build sharedMarkedReadPool.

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
		liveHasDate := genericLiveHasDateSlot(live.Slots)
		sawRuleAFail := false
		sawOtherSkip := false
		allowLaterPause := live.IsTDS && requireExactUUID && !integrations.MockReplaySession(mockDb)
		tierCands := genericPartitionCandsByPauseTier(mockDb, idxUse, resUse.Candidates, allowLaterPause)
		var pollEligible []*models.Mock
		var openHookRaw []byte
		var openHookOK bool
		if hasPayloadHook() && live.IsTDS && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
			openHookRaw, openHookOK = applyGenericPayloadHook(liveRaw)
		}
		var liveFilterSlots []outsideReadFilterSlot
		if live.IsTDS {
			liveFilterSlots = extractOutsideReadFilterSlots(liveRaw)
		}
		for tierIdx, tier := range tierCands {
			if len(tier) == 0 {
				continue
			}
			var diskByName map[string]*models.Mock
			if allowLaterPause {
				diskByName = genericResolveMissingCandsByName(ctx, mockDb, allMocks, &byName, idxUse, tier)
			}
			for _, ri := range tier {
				name := idxUse.RecName(ri)
				var cand *models.Mock
				if pos := resolveGenericPoolIdxByName(allMocks, &byName, ri, name); pos >= 0 {
					cand = allMocks[pos]
				} else if diskByName != nil {
					cand = diskByName[name]
				}
				if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
					sawOtherSkip = true
					continue
				}
				if outsideMockOwnedByTest(mockDb, cand) || (!live.IsTDS && genericMockInFuturePause(mockDb, cand)) || (!integrations.InBackground(mockDb, cand.Name) && !genericOutsideMockBelongsToNoTest(mockDb, cand)) {
					sawOtherSkip = true
					continue
				}
				noteGenericCandidateVisitForTest()
				if !genericReadCandidateSafeSlotsMatchWithAppMade(mockDb, cand, live, requireExactUUID, provenWD, openAppMade, baseOpts.IsKnownRecordedValue) {
					sawOtherSkip = true
					continue
				}
				if genericMockHasRequestMask(cand) && genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
					sawRuleAFail = true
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
				if live.IsTDS {
					if okOpen, _ := openTestTDSOutsideReadAllowedWithHook(mockDb, cand, sentReq, liveRaw, liveFilterSlots, allMocks, &poolCache, candOpts, true, openHookRaw, openHookOK); !okOpen {
						sawRuleAFail = true
						continue
					}
				} else if !outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allMocks, &poolCache, candOpts, true, false, true, nil, false) {
					sawRuleAFail = true
					continue
				}
				if !genericFinalMayServe(mockDb, cand, reqBuff, allMocks) {
					sawRuleAFail = true
					continue
				}
				if idxUse.AllAnswersEqual || tierIdx == 2 {
					return cand, false
				}
				pollEligible = append(pollEligible, cand)
			}
			if len(pollEligible) > 0 {
				break
			}
		}
		if len(pollEligible) > 0 {
			won, _ := pickGenericPollReadCandidate(mockDb, pollEligible, nil)
			if won != nil {
				return won, false
			}
		}
		if sawRuleAFail && !sawOtherSkip {
			// Undated non-UUID MS-TDS reads with embedded JSON params (such as
			// reordered JSON lists/keys) cannot be judged by raw-string Rule A
			// alone; fall through to sharedOutsideReadBucketCanFastRefuseKind +
			// findDynamicValMatch for exact fast == full parity.
			if live.IsTDS && !hasUUID && !liveHasDate && strings.Contains(live.ShapeKey, ":json:") {
				return nil, false
			}
			return nil, true
		}
		return nil, false
	}

	// Fast O(1) hooked lookup for request-masked MS-TDS reads across RAM and
	// evicted disk pauses before unmarked/marked fallbacks.
	if wonHook := tryGenericTDSHookedShapeBucketRead(
		ctx, mockDb, reqBuff, liveRaw, live, qOptsAll, allMocks, refused, baseOpts, openAppMade,
		nil, true, !integrations.MockReplaySession(mockDb),
	); wonHook != nil {
		return true, copyResp(wonHook), wonHook, live.ShapeKey
	}
	sawBigShape := false
	// Step 1: exact-UUID / safe-slot view (UUIDSafeInView=hasUUID) so recorded
	// UUIDs ("today" in mix12k) and non-TDS Generic reads hit their own bucket
	// directly in O(1) without per-caller slow walks. Small (<= 256) TDS open
	// reads stay on matchOpenTestOutsideChangedRead so pause-order consumption
	// stays identical between fast and full paths.
	if hasUUID || !live.IsTDS || genericPoolPredominantlyRequestMasked(bgUnf) {
		exactTag := formatGenericShapeBucketViewTag("openread_exact:po="+strconv.FormatBool(presentOnly), false, bgUnf)
		if idxExact, okEx := getOrBuildGenericShapeBucketIndexModeWithAppMade(ctx, mockDb, exactTag, live, hasUUID, openAppMade, nil, bgUnf); okEx && (idxExact.NumRecs > 0 || len(getMarked()) > 0) {
			if idxExact.NumRecs == 0 {
				if wonM := tryMarked("openread_exact", qOptsAll); wonM != nil {
					return true, copyResp(wonM), wonM, live.ShapeKey
				}
				if exactRefusable {
					return true, nil, nil, ""
				}
			} else {
				if idxExact.NumRecs > genericShapeBucketBigShapeThreshold {
					sawBigShape = true
				}
				exactQuerySlots := live.Slots
				if hasUUID && live.IsTDS {
					exactQuerySlots = applyGenericAppMadeUnsafeSlots(live.Slots, openAppMade)
				}
				resExAll := idxExact.Query(exactQuerySlots, qOptsAll)
				exSlots := exactQuerySlots
				var exProvenWD []bool
				if resExAll.NeverRecorded {
					if wonM := tryMarked("openread_exact", qOptsAll); wonM != nil {
						return true, copyResp(wonM), wonM, live.ShapeKey
					}
					resExAll, exSlots, exProvenWD = genericRetryReadWithProvenWeekday(ctx, mockDb, idxExact, resExAll, live, qOptsAll, bgUnf)
				}
				noteGenericShapeBucketQuery(ctx, "open_read_exact_all", live, resExAll)
				if !resExAll.UseSlowPath && !idxExact.HasVariableArity && !resExAll.UUIDPositionDroppedForSize {
					if resExAll.NeverRecorded {
						if exactRefusable {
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
								if won != nil {
									return true, copyResp(won), won, live.ShapeKey
								}
								if winEnded && exactRefusable {
									if wonM := tryMarked("openread_exact", qOptsEx); wonM != nil {
										return true, copyResp(wonM), wonM, live.ShapeKey
									}
									if sawBigShape {
										if fbH, fbWon := tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOptsEx, allMocks, baseOpts, "openread:exact_winend", openEligible); fbH {
											if fbWon != nil {
												return true, copyResp(fbWon), fbWon, live.ShapeKey
											}
											return true, nil, nil, ""
										}
									}
									return false, nil, nil, ""
								}
								if wonM := tryMarked("openread_exact", qOptsEx); wonM != nil {
									return true, copyResp(wonM), wonM, live.ShapeKey
								}
								if refuseBad {
									return true, nil, nil, ""
								}
							} else if len(resEx.Candidates) > 0 && (!live.IsTDS || sawBigShape || len(resEx.Candidates) > 16 || len(exProvenWD) > 0 || !idxExact.AllAnswersEqual) {
								won, refuseBad := pickSmallBucketRead(idxExact, resEx, qOptsEx, hasUUID, exProvenWD)
								if won != nil {
									return true, copyResp(won), won, live.ShapeKey
								}
								if wonM := tryMarked("openread_exact", qOptsEx); wonM != nil {
									return true, copyResp(wonM), wonM, live.ShapeKey
								}
								if refuseBad {
									return true, nil, nil, ""
								}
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
	if !okIdx || (idx.NumRecs == 0 && len(getMarked()) == 0) {
		if !okIdx && len(allMocks) > genericShapeBucketBigShapeThreshold && (ctx == nil || ctx.Err() == nil) {
			if fbH, fbWon := tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOptsAll, allMocks, baseOpts, "openread:trunc", openEligible); fbH {
				if fbWon != nil {
					return true, copyResp(fbWon), fbWon, live.ShapeKey
				}
				return true, nil, nil, ""
			}
		}
		return false, nil, nil, ""
	}
	if idx.NumRecs == 0 {
		if wonM := tryMarked("openread", qOptsAll); wonM != nil {
			return true, copyResp(wonM), wonM, live.ShapeKey
		}
		return true, nil, nil, ""
	}
	if idx.NumRecs > genericShapeBucketBigShapeThreshold {
		sawBigShape = true
	}
	resAll := idx.Query(live.Slots, qOptsAll)
	allSlots := live.Slots
	var provenWD []bool
	if resAll.NeverRecorded {
		if wonM := tryMarked("openread", qOptsAll); wonM != nil {
			return true, copyResp(wonM), wonM, live.ShapeKey
		}
		resAll, allSlots, provenWD = genericRetryReadWithProvenWeekday(ctx, mockDb, idx, resAll, live, qOptsAll, bgUnf)
	}
	noteGenericShapeBucketQuery(ctx, "open_read_all", live, resAll)
	if resAll.UseSlowPath {
		if sawBigShape {
			if fbH, fbWon := tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOptsAll, allMocks, baseOpts, "openread:fb", openEligible); fbH {
				if fbWon != nil {
					return true, copyResp(fbWon), fbWon, live.ShapeKey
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
	if !live.IsTDS || knownRecUUID {
		if sawBigShape {
			return true, nil, nil, ""
		}
		return false, nil, nil, ""
	}
	// For a scalar-UUID SQL Server read (not a JSON container with a top-level
	// request_id beside an unchanged list), once the open test's own recordings
	// of this SQL shape are spent and exact-UUID Step 1 missed, serve a matching
	// marked outside recording if present and refuse otherwise (never falling
	// through to an unmarked foreign row).
	allUnknownTopAreAppMade := openAppMade != nil
	if allUnknownTopAreAppMade {
		anyAppMadeSlot := false
		for _, sl := range live.Slots {
			if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotUUID {
				continue
			}
			v := strings.TrimSpace(sl.Value)
			if v == "" || (baseOpts.IsKnownRecordedValue != nil && baseOpts.IsKnownRecordedValue(v)) {
				continue
			}
			if openAppMade.hasField(sl.FieldName) {
				anyAppMadeSlot = true
			} else {
				allUnknownTopAreAppMade = false
				break
			}
		}
		if !anyAppMadeSlot {
			allUnknownTopAreAppMade = false
		}
	}
	if hasUUID && !strings.Contains(live.ShapeKey, ":json:") && !allUnknownTopAreAppMade && openTestHasAnsweredOwnTDSReadShape(mockDb, liveRaw) {
		if wonM := tryMarked("openread", qOpts); wonM != nil {
			return true, copyResp(wonM), wonM, live.ShapeKey
		}
		return true, nil, nil, ""
	}
	if res.GiantBucket {
		won, refuseBad, winEnded := tryGenericShapeBucketClaimTDSRead(
			ctx, mockDb, reqBuff, liveRaw, live, allSlots, provenWD, idx, res, qOpts,
			allMocks, refused, baseOpts, false, true, nil,
		)
		if won != nil {
			return true, copyResp(won), won, live.ShapeKey
		}
		if winEnded {
			if wonM := tryMarked("openread", qOpts); wonM != nil {
				return true, copyResp(wonM), wonM, live.ShapeKey
			}
			if sawBigShape {
				if fbH, fbWon := tryGenericShapeBucketSharedReadFallback(ctx, mockDb, reqBuff, liveRaw, live, qOpts, allMocks, baseOpts, "openread:winend", openEligible); fbH {
					if fbWon != nil {
						return true, copyResp(fbWon), fbWon, live.ShapeKey
					}
					return true, nil, nil, ""
				}
			}
			return false, nil, nil, ""
		}
		if wonM := tryMarked("openread", qOpts); wonM != nil {
			return true, copyResp(wonM), wonM, live.ShapeKey
		}
		if refuseBad {
			return true, nil, nil, ""
		}
		return false, nil, nil, ""
	}
	if len(res.Candidates) > 0 && (!live.IsTDS || sawBigShape || len(res.Candidates) > 16 || len(provenWD) > 0) {
		won, refuseBad := pickSmallBucketRead(idx, res, qOpts, false, provenWD)
		if won != nil {
			return true, copyResp(won), won, live.ShapeKey
		}
		if wonM := tryMarked("openread", qOpts); wonM != nil {
			return true, copyResp(wonM), wonM, live.ShapeKey
		}
		if refuseBad {
			return true, nil, nil, ""
		}
	}
	if sawBigShape {
		return true, nil, nil, ""
	}
	return false, nil, nil, ""
}

// genericReadExactRefusable for ShapeBucketIndex
// exact-UUID views (both gap and open-test paths):
// - Any unknown UUID INSIDE a JSON list ("[" in FieldName) is refusable.
// - On MS-TDS, a brand-new top-level UUID (e.g. request_id, no "[") beside
// an unchanged/known/dated list must NOT hard-refuse on idxExact miss; it
// falls through to idxWild -> outsideRuleACandidateAllowed /
// jsonContainerListHasNonDateDiff so Row 1 keeps MS-TDS's answer while
// Rows 2 and 3 (new list ID) refuse.
func genericReadExactRefusable(live GenericShapeBucketLive, hasUUID bool, baseOpts dynamicval.Options, appMade *genericShapeAppMadeInfo) (knownRecUUID bool, exactRefusable bool) {
	if !hasUUID {
		return false, true
	}
	if !live.IsTDS {
		known := liveReadHasKnownRecordedUUID(live.Slots, baseOpts)
		return known, true
	}
	var anyKnown, anyUnknownList, anyUnknownTop, anyUnknownAppMade bool
	for _, sl := range live.Slots {
		if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotUUID {
			continue
		}
		v := strings.TrimSpace(sl.Value)
		if v == "" {
			continue
		}
		known := baseOpts.IsKnownRecordedValue != nil && baseOpts.IsKnownRecordedValue(v)
		if known {
			anyKnown = true
		} else if appMade.hasField(sl.FieldName) {
			anyUnknownAppMade = true
			continue
		} else if strings.Contains(sl.FieldName, "[") {
			anyUnknownList = true
		} else {
			anyUnknownTop = true
		}
	}
	if anyUnknownList {
		return anyKnown, true
	}
	if anyUnknownTop || anyUnknownAppMade {
		return false, false
	}
	return anyKnown, anyKnown
}

func genericMockInFuturePause(mockDb integrations.MockMemDb, cand *models.Mock) bool {
	if mockDb == nil || cand == nil || integrations.MockReplaySession(mockDb) {
		return false
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(unwrapGenericRootDB(mockDb))
	if !hasP || schedP == nil || curP < 0 {
		return false
	}
	rp, placed := integrations.RecordingPauseIndex(schedP, cand)
	return placed && rp > curP
}

// genericLaterPauseLookupBatch coalesces concurrent by-name RecordedSet
// lookups into a single pass without retaining any full *models.Mock after
// the batch finishes.
type genericLaterPauseLookupBatch struct {
	done chan struct{}
	want map[string]*models.Mock
}

func (s *genericDynamicEchoState) lookupRecordedMocksByNameBatched(
	ctx context.Context,
	db integrations.MockMemDb,
	names []string,
) map[string]*models.Mock {
	if len(names) == 0 || db == nil || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	root := unwrapGenericRootDB(db)
	if root == nil {
		root = db
	}
	out := make(map[string]*models.Mock, len(names))
	var missing []string
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, dup := out[n]; dup {
			continue
		}
		if mk, okL, err := integrations.LoadWindowMockByName(db, models.GENERIC, n); err == nil && okL && mk != nil {
			out[n] = mk
			continue
		}
		if mk, okL, err := integrations.LoadRecordedSetMockByName(db, models.GENERIC, n); err == nil && okL && mk != nil {
			out[n] = mk
			continue
		}
		out[n] = nil
		missing = append(missing, n)
	}
	if len(missing) == 0 {
		return out
	}
	if s == nil {
		want := make(map[string]*models.Mock, len(missing))
		for _, n := range missing {
			want[n] = nil
		}
		rem := len(want)
		_, _ = integrations.RangeAllRecordedSet(root, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if _, ok := want[name]; !ok || want[name] != nil {
				return true
			}
			if mk, err := load(); err == nil && mk != nil && mk.Kind == models.GENERIC {
				want[name] = mk
				rem--
				if rem == 0 {
					return false
				}
			}
			return true
		})
		for _, n := range missing {
			if mk := want[n]; mk != nil {
				out[n] = mk
			}
		}
		return out
	}

	s.laterPauseMu.Lock()
	batch := s.laterPauseBatch
	leader := false
	if batch == nil {
		batch = &genericLaterPauseLookupBatch{
			done: make(chan struct{}),
			want: make(map[string]*models.Mock, len(missing)+8),
		}
		s.laterPauseBatch = batch
		leader = true
	}
	for _, n := range missing {
		if _, exists := batch.want[n]; !exists {
			batch.want[n] = nil
		}
	}
	s.laterPauseMu.Unlock()

	if leader {
		func() {
			var wantSnap map[string]*models.Mock
			defer func() {
				s.laterPauseMu.Lock()
				if s.laterPauseBatch == batch {
					s.laterPauseBatch = nil
				}
				if wantSnap != nil {
					batch.want = wantSnap
				}
				close(batch.done)
				s.laterPauseMu.Unlock()
			}()
			// Brief yield so concurrent callers in a 200-conn wave coalesce into
			// this single pass before detaching the batch.
			runtime.Gosched()
			s.laterPauseMu.Lock()
			if s.laterPauseBatch == batch {
				s.laterPauseBatch = nil
			}
			wantSnap = make(map[string]*models.Mock, len(batch.want))
			for n := range batch.want {
				wantSnap[n] = nil
			}
			s.laterPauseMu.Unlock()

			rem := len(wantSnap)
			if rem > 0 {
				_, _ = integrations.RangeAllRecordedSet(root, func(name string, load func() (*models.Mock, error)) bool {
					if _, ok := wantSnap[name]; !ok || wantSnap[name] != nil {
						return true
					}
					if mk, err := load(); err == nil && mk != nil && mk.Kind == models.GENERIC {
						wantSnap[name] = mk
						rem--
						if rem == 0 {
							return false
						}
					}
					return true
				})
			}
		}()
	} else {
		if ctx != nil {
			select {
			case <-batch.done:
			case <-ctx.Done():
				return out
			}
		} else {
			<-batch.done
		}
	}

	s.laterPauseMu.Lock()
	for _, n := range missing {
		if mk := batch.want[n]; mk != nil {
			out[n] = mk
		}
	}
	s.laterPauseMu.Unlock()
	return out
}

// genericPartitionCandsByPauseTier splits candidate recIdxs into strict pause
// tiers: [0] present pause, [1] earlier/unplaced pauses, [2] later pauses
// (populated only when allowLaterPause is true, for MS-TDS reads
//.
func genericPartitionCandsByPauseTier(
	mockDb integrations.MockMemDb,
	idx *integrations.ShapeBucketIndex,
	cands []uint32,
	allowLaterPause bool,
) [3][]uint32 {
	var tiers [3][]uint32
	if len(cands) == 0 {
		return tiers
	}
	if !allowLaterPause || mockDb == nil || idx == nil {
		tiers[0] = cands
		return tiers
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(unwrapGenericRootDB(mockDb))
	if !hasP || schedP == nil || curP < 0 {
		tiers[0] = cands
		return tiers
	}
	for _, ri := range cands {
		rp := idx.RecPauseIdx(ri)
		switch {
		case rp == curP:
			tiers[0] = append(tiers[0], ri)
		case rp > curP:
			tiers[2] = append(tiers[2], ri)
		default:
			tiers[1] = append(tiers[1], ri)
		}
	}
	return tiers
}

func genericResolveMissingCandsByName(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	allMocks []*models.Mock,
	byName *map[string]int,
	idx *integrations.ShapeBucketIndex,
	tier []uint32,
) map[string]*models.Mock {
	var missing []string
	for _, ri := range tier {
		name := idx.RecName(ri)
		if name == "" {
			continue
		}
		if resolveGenericPoolIdxByName(allMocks, byName, ri, name) < 0 {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	echo, _, _, _ := getGenericDynamicEcho(mockDb)
	return echo.lookupRecordedMocksByNameBatched(ctx, mockDb, missing)
}

// getOrBuildTDSRecordedWriteByUUID builds a compact per-recSetGen map from
// normalized lowercase UUID -> recorded MS-TDS write mock names (zero full
// *models.Mock retained) via one single-flight RangeAllRecordedSetRequestsOnly
// pass. so recorded MS-TDS writes with today's date
// resolve their own recording by exact ID across pauses.
func (s *genericDynamicEchoState) getOrBuildTDSRecordedWriteByUUID(
	ctx context.Context,
	db integrations.MockMemDb,
) map[string][]string {
	if s == nil || db == nil {
		return nil
	}
	root := unwrapGenericRootDB(db)
	if root == nil {
		root = db
	}
	gen, hasGen := integrations.RecordedSetGenOf(root)
	for {
		s.tdsWriteUUIDMu.Lock()
		if s.tdsWriteUUIDScanned && (!hasGen || (s.tdsWriteUUIDHasGen && s.tdsWriteUUIDGen == gen)) {
			cached := s.tdsWriteUUIDIdx
			s.tdsWriteUUIDMu.Unlock()
			return cached
		}
		if wait := s.tdsWriteUUIDWait; wait != nil {
			s.tdsWriteUUIDMu.Unlock()
			if ctx != nil {
				select {
				case <-wait:
				case <-ctx.Done():
					return nil
				}
			} else {
				<-wait
			}
			continue
		}
		wait := make(chan struct{})
		s.tdsWriteUUIDWait = wait
		s.tdsWriteUUIDMu.Unlock()

		// Walk the recorded set with ZERO locks held so test-boundary callbacks
		// (swapMu -> echo.mu -> tdsWriteUUIDMu) never deadlock against Range*.
		return func() map[string][]string {
			defer func() {
				s.tdsWriteUUIDMu.Lock()
				if s.tdsWriteUUIDWait == wait {
					s.tdsWriteUUIDWait = nil
				}
				close(wait)
				s.tdsWriteUUIDMu.Unlock()
			}()
			idx := make(map[string][]string, 64)
			addMock := func(m *models.Mock) {
				if m == nil || m.Kind != models.GENERIC || m.Name == "" || len(m.Spec.GenericRequests) == 0 {
					return
				}
				if genericMockHasRequestMask(m) {
					return
				}
				raw, ok := mockRecordedRawBounded(m)
				if !ok || len(raw) < 8 || (raw[0] != 0x01 && raw[0] != 0x03) {
					return
				}
				if !isTDSOutsideWritePacket(raw) {
					return
				}
				uuids := collectGenericRawUUIDs(raw)
				for _, u := range uuids {
					lu := strings.ToLower(u)
					names := idx[lu]
					if len(names) == 0 || names[len(names)-1] != m.Name {
						idx[lu] = append(names, m.Name)
					}
				}
			}
			loadErr := false
			whole, err := integrations.RangeAllRecordedSetRequestsOnly(root, func(_ string, load func() (*models.Mock, error)) bool {
				if ctx != nil && ctx.Err() != nil {
					return false
				}
				m, lerr := load()
				if lerr != nil {
					loadErr = true
					return true
				}
				if m == nil {
					return true
				}
				addMock(m)
				return true
			})
			if err == nil && whole && !loadErr && (ctx == nil || ctx.Err() == nil) {
				afterGen, afterHasGen := integrations.RecordedSetGenOf(root)
				s.tdsWriteUUIDMu.Lock()
				if !hasGen || (afterHasGen && afterGen == gen) {
					s.tdsWriteUUIDIdx = idx
					s.tdsWriteUUIDScanned = true
					s.tdsWriteUUIDGen = gen
					s.tdsWriteUUIDHasGen = hasGen
				}
				s.tdsWriteUUIDMu.Unlock()
				return idx
			}
			return nil
		}()
	}
}

// tryGenericTDSRecordedWriteByOwnID for
// SQL Server recorded writes carrying known recorded UUID(s) with today's date
// in BOTH between-tests and open-test states:
// - Present pause -> earlier pauses -> later pause (only when no present or
// earlier recording holds this ID; a later-pause recording is never used
// up).
// - Full comparison of everything except calendar date; never another write's
// ID or answer.
func tryGenericTDSRecordedWriteByOwnID(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	liveRaw []byte,
	livePrep *preparedGenericPayload,
	live GenericShapeBucketLive,
	pool []*models.Mock,
	echo *genericDynamicEchoState,
	echoEpoch uint64,
	scopeKey genericDynamicScopeKey,
	hasScope bool,
	baseOpts dynamicval.Options,
	refused map[any]struct{},
	isGloballySpent func(*models.Mock) bool,
) (handled bool, won *models.Mock, bindings []genericDynamicBinding) {
	if mockDb == nil || echo == nil || len(liveRaw) == 0 || integrations.MockReplaySession(mockDb) {
		return false, nil, nil
	}
	liveUUIDs := collectGenericRawUUIDs(liveRaw)
	if len(liveUUIDs) == 0 {
		return false, nil, nil
	}
	idx := echo.getOrBuildTDSRecordedWriteByUUID(ctx, mockDb)
	if len(idx) == 0 {
		return false, nil, nil
	}
	// Intersect mock names containing ALL live UUIDs.
	var candNames []string
	for i, u := range liveUUIDs {
		list := idx[strings.ToLower(u)]
		if len(list) == 0 {
			return false, nil, nil
		}
		if i == 0 {
			candNames = list
			continue
		}
		set := make(map[string]struct{}, len(list))
		for _, n := range list {
			set[n] = struct{}{}
		}
		var next []string
		for _, n := range candNames {
			if _, ok := set[n]; ok {
				next = append(next, n)
			}
		}
		if len(next) == 0 {
			return false, nil, nil
		}
		candNames = next
	}
	var poolByName map[string]int
	if len(pool) >= 64 {
		poolByName = echo.getOrBuildPoolNameMap(mockDb, echoEpoch, pool)
	}
	resolved := make([]*models.Mock, 0, len(candNames))
	var missing []string
	for _, n := range candNames {
		var mk *models.Mock
		if poolByName != nil {
			if pos, ok := poolByName[n]; ok && pos < len(pool) {
				mk = pool[pos]
			}
		} else {
			for _, p := range pool {
				if p != nil && p.Name == n {
					mk = p
					break
				}
			}
		}
		if mk != nil {
			resolved = append(resolved, mk)
		} else {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		byName := echo.lookupRecordedMocksByNameBatched(ctx, mockDb, missing)
		for _, n := range missing {
			if mk := byName[n]; mk != nil {
				resolved = append(resolved, mk)
			}
		}
	}
	if len(resolved) == 0 {
		return false, nil, nil
	}
	sort.SliceStable(resolved, func(i, j int) bool {
		return earlierRecordedGeneric(resolved[i], resolved[j])
	})
	root := unwrapGenericRootDB(mockDb)
	if root == nil {
		root = mockDb
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(root)
	var tiers [3][]*models.Mock
	for _, mk := range resolved {
		if mk == nil || len(mk.Spec.GenericResponses) == 0 || isRefusedMock(refused, mk) {
			continue
		}
		if outsideMockOwnedByTest(mockDb, mk) || !genericOutsideMockBelongsToNoTest(mockDb, mk) {
			continue
		}
		if !hasP || schedP == nil || curP < 0 {
			tiers[0] = append(tiers[0], mk)
			continue
		}
		rp, placed := integrations.RecordingPauseIndex(schedP, mk)
		switch {
		case placed && rp == curP:
			tiers[0] = append(tiers[0], mk)
		case placed && rp > curP:
			tiers[2] = append(tiers[2], mk)
		default:
			tiers[1] = append(tiers[1], mk)
		}
	}
	if livePrep == nil {
		livePrep = prepareGenericPayload(liveRaw, true)
	}
	if livePrep == nil {
		return false, nil, nil
	}
	qOpts := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, false)
	liveHasDate := genericLiveHasDateSlot(live.Slots)
	storeClaim := genericShapeBucketStoreClaimOf(ctx)
	sawMatchedInEarlierOrCur := false
	for tierIdx, tier := range tiers {
		if len(tier) == 0 {
			continue
		}
		if tierIdx == 2 && sawMatchedInEarlierOrCur {
			break
		}
		for _, cand := range tier {
			recRaw, okR := mockRecordedRawBounded(cand)
			if !okR || len(recRaw) == 0 {
				continue
			}
			if liveHasDate && genericCandidateDateMismatchesClock(ctx, cand, live, qOpts, baseOpts) {
				continue
			}
			candOpts := baseOpts
			candOpts.RecordedAt = cand.Spec.ReqTimestampMock
			if candOpts.AppZone == nil {
				candOpts.AppZone = qOpts.AppZone
			}
			if genericWriteListHasNewNonDateID(cand, liveRaw, candOpts) {
				continue
			}
			recPrep := prepareGenericPayload(recRaw, false)
			if recPrep == nil {
				continue
			}
			work := 0
			res := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, candOpts, echo, scopeKey, hasScope, true, nil, nil, &work)
			if !res.matched || res.aborted || res.opaqueBinaryDiff || res.unclearCount > 0 || res.anyUnclear || genericLiveHasNonDateDynamicDiff(res) {
				continue
			}
			if tierIdx != 2 {
				sawMatchedInEarlierOrCur = true
				if isGloballySpent != nil && isGloballySpent(cand) {
					continue
				}
				if storeClaim != nil && storeClaim.claim != nil {
					if !storeClaim.claim(cand) {
						continue
					}
					storeClaim.claimed = cand
				}
			}
			return true, cand, res.bindings
		}
	}
	return false, nil, nil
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
