package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type genericMaskedClearValSlot struct{}
type tdsHookRecordedValSlot struct{}

const (
	maxGenericMaskedClearValEntries     = 250000
	maxGenericMaskedClearValPerRec      = 8192
	maxTDSHookRecordedValEntries        = 500000
	maxTDSHookRecordedValEntriesPerMock = 256
)

type genericMaskedClearValState struct {
	mu        sync.Mutex
	built     bool
	builtKey  uint64
	failedKey uint64
	building  chan struct{}
	hashes    map[[16]byte]struct{}
	hooked    bool
}

func (st *genericMaskedClearValState) armWhenRestaged(mockDb integrations.MockMemDb) {
	st.mu.Lock()
	if st.hooked {
		st.mu.Unlock()
		return
	}
	st.hooked = true
	st.mu.Unlock()
	integrations.WhenRestaged(mockDb, genericMaskedClearValSlot{}, func() {
		st.mu.Lock()
		st.built = false
		st.builtKey = 0
		st.failedKey = 0
		st.hashes = nil
		st.hooked = false
		st.mu.Unlock()
	})
}

func genericMaskedSetKey(mockDb integrations.MockMemDb) (uint64, bool) {
	if mockDb == nil {
		return 0, false
	}
	if gen, ok := integrations.RecordedSetGenOf(mockDb); ok && gen != 0 {
		return gen, true
	}
	if ep, ok := integrations.StagingEpochOf(mockDb); ok && ep != 0 {
		return ep, true
	}
	return 0, false
}

func genericMaskedClearValHash(shapeKey, field, val string) [16]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(shapeKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(field))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(val))
	var full [32]byte
	h.Sum(full[:0])
	var out [16]byte
	copy(out[:], full[:16])
	return out
}

func buildGenericMaskedClearValHashesWithExtra(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	filtered []*models.Mock,
	sessionInWin []*models.Mock,
	extraMocks []*models.Mock,
) (map[[16]byte]struct{}, bool, bool) {
	hashes := make(map[[16]byte]struct{}, 128)
	cleanBuild := true
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return
		}
		recFrames := genericMockRequestFrames(m)
		if len(recFrames) == 0 {
			return
		}
		recRaw := joinGenericFrames(recFrames)
		mShape := genericMaskedShapeOf(len(recFrames), recRaw)
		if mShape == "" {
			return
		}
		entries := extractGenericClearEntries(recRaw)
		if len(entries) > maxGenericMaskedClearValPerRec {
			// Oversized single recording leaves the fallback alone without
			// disabling neighbours of the same shape.
			return
		}
		for _, e := range entries {
			if e.Field == "" || e.Value == "" {
				continue
			}
			if len(hashes) >= maxGenericMaskedClearValEntries {
				cleanBuild = false
				return
			}
			hashes[genericMaskedClearValHash(mShape, e.Field, e.Value)] = struct{}{}
		}
	}
	visit := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			cleanBuild = false
			return false
		}
		m, lErr := load()
		if lErr != nil {
			cleanBuild = false
			return false
		}
		addMock(m)
		return cleanBuild
	}

	whole, err := integrations.RangeRecordedSetRequestsOnly(mockDb, models.GENERIC, visit)
	if err != nil || !cleanBuild {
		return nil, false, false
	}
	if !whole {
		w2, err2 := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
		if err2 != nil || !cleanBuild {
			return nil, false, false
		}
		whole = w2
	}
	if !whole {
		if curKey, ok := genericMaskedSetKey(mockDb); ok && !integrations.KeptGeneration(curKey) {
			return nil, false, false
		}
		stMocks, sErr := mockDb.GetStartupMocks()
		if sErr != nil {
			return nil, false, false
		}
		for _, m := range stMocks {
			addMock(m)
			if !cleanBuild {
				return nil, false, false
			}
		}
		sesMocks, sesErr := mockDb.GetSessionScopedMocks()
		if sesErr != nil {
			return nil, false, false
		}
		for _, m := range sesMocks {
			addMock(m)
			if !cleanBuild {
				return nil, false, false
			}
		}
		if echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb); echo != nil && hasScope {
			for _, m := range echo.answeredOwnMocksSnapshot(scopeKey, hasScope) {
				addMock(m)
				if !cleanBuild {
					return nil, false, false
				}
			}
		}
	}
	for _, m := range filtered {
		addMock(m)
		if !cleanBuild {
			return nil, false, false
		}
	}
	for _, m := range sessionInWin {
		addMock(m)
		if !cleanBuild {
			return nil, false, false
		}
	}
	if !whole {
		for _, m := range extraMocks {
			addMock(m)
			if !cleanBuild {
				return nil, false, false
			}
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false, false
	}
	return hashes, whole, true
}

func getOrBuildGenericMaskedClearValLookup(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	filtered []*models.Mock,
	sessionInWin []*models.Mock,
	liveShape string,
) (func(field, val string) bool, bool) {
	return getOrBuildGenericMaskedClearValLookupWithExtra(ctx, mockDb, filtered, sessionInWin, nil, liveShape)
}

func getOrBuildGenericMaskedClearValLookupWithExtra(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	filtered []*models.Mock,
	sessionInWin []*models.Mock,
	extraMocks []*models.Mock,
	liveShape string,
) (func(field, val string) bool, bool) {
	curKey, curOK := genericMaskedSetKey(mockDb)
	var st *genericMaskedClearValState
	if curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
		if v, kept := integrations.Keep(mockDb, genericMaskedClearValSlot{}, func() any {
			return &genericMaskedClearValState{}
		}); kept {
			st, _ = v.(*genericMaskedClearValState)
		}
	}

	var setHashes map[[16]byte]struct{}
	if st != nil {
		for {
			curKey, curOK = genericMaskedSetKey(mockDb)
			if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
				break
			}
			st.mu.Lock()
			if st.built && st.builtKey == curKey {
				setHashes = st.hashes
				st.mu.Unlock()
				break
			}
			if st.failedKey == curKey {
				st.mu.Unlock()
				return nil, false
			}
			if waitCh := st.building; waitCh != nil {
				st.mu.Unlock()
				if ctx != nil {
					select {
					case <-waitCh:
					case <-ctx.Done():
						return nil, false
					}
				} else {
					<-waitCh
				}
				if ctx != nil && ctx.Err() != nil {
					return nil, false
				}
				continue
			}
			ch := make(chan struct{})
			st.building = ch
			st.mu.Unlock()

			builtHashes, okBuilt := func() (map[[16]byte]struct{}, bool) {
				armRestage := false
				defer func() {
					st.mu.Lock()
					if st.building == ch {
						st.building = nil
					}
					st.mu.Unlock()
					close(ch)
					if armRestage {
						st.armWhenRestaged(mockDb)
					}
				}()
				hashes, whole, ok := buildGenericMaskedClearValHashesWithExtra(ctx, mockDb, filtered, sessionInWin, extraMocks)
				ctxCanceled := ctx != nil && ctx.Err() != nil
				afterKey, afterOK := genericMaskedSetKey(mockDb)
				sameGen := afterOK && afterKey == curKey && integrations.KeptGeneration(curKey)
				st.mu.Lock()
				if ok && !ctxCanceled && sameGen {
					if whole {
						st.hashes = hashes
						st.builtKey = curKey
						st.failedKey = 0
						st.built = true
						armRestage = true
					}
				} else if !ok && !ctxCanceled && sameGen {
					st.failedKey = curKey
					armRestage = true
				}
				st.mu.Unlock()
				if ok && !ctxCanceled {
					return hashes, true
				}
				return nil, false
			}()
			if !okBuilt {
				return nil, false
			}
			setHashes = builtHashes
			break
		}
	}

	if setHashes == nil {
		hashes, _, ok := buildGenericMaskedClearValHashesWithExtra(ctx, mockDb, filtered, sessionInWin, extraMocks)
		if !ok {
			return nil, false
		}
		setHashes = hashes
	}

	lookup := func(field, val string) bool {
		_, hit := setHashes[genericMaskedClearValHash(liveShape, field, val)]
		return hit
	}
	return lookup, true
}

type tdsHookRecordedValState struct {
	mu        sync.Mutex
	built     bool
	builtKey  uint64
	failedKey uint64
	building  chan struct{}
	hashes    map[[16]byte]struct{}
	hooked    bool
}

func (st *tdsHookRecordedValState) armWhenRestaged(mockDb integrations.MockMemDb) {
	st.mu.Lock()
	if st.hooked {
		st.mu.Unlock()
		return
	}
	st.hooked = true
	st.mu.Unlock()
	integrations.WhenRestaged(mockDb, tdsHookRecordedValSlot{}, func() {
		st.mu.Lock()
		st.built = false
		st.builtKey = 0
		st.failedKey = 0
		st.hashes = nil
		st.hooked = false
		st.mu.Unlock()
	})
}

func buildTDSHookRecordedValHashes(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	extraMocks []*models.Mock,
) (map[[16]byte]struct{}, bool, bool) {
	hashes := make(map[[16]byte]struct{}, 128)
	cleanBuild := true
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return
		}
		recFrames := genericMockRequestFrames(m)
		if len(recFrames) == 0 {
			return
		}
		recRaw := joinGenericFrames(recFrames)
		if len(recRaw) < 8 || (recRaw[0] != 0x01 && recRaw[0] != 0x03) {
			return
		}
		entries := extractGenericClearEntries(recRaw)
		if len(entries) > maxTDSHookRecordedValEntriesPerMock {
			// Oversized recording leaves only itself out without poisoning siblings.
			return
		}
		for _, e := range entries {
			if len(e.Value) < 6 {
				continue
			}
			if len(hashes) >= maxTDSHookRecordedValEntries {
				cleanBuild = false
				return
			}
			hashes[genericMaskedClearValHash("", "", e.Value)] = struct{}{}
		}
	}
	visit := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			cleanBuild = false
			return false
		}
		m, lErr := load()
		if lErr != nil {
			cleanBuild = false
			return false
		}
		addMock(m)
		return cleanBuild
	}
	whole := false
	if mockDb != nil {
		w1, err := integrations.RangeRecordedSetRequestsOnly(mockDb, models.GENERIC, visit)
		if err != nil || !cleanBuild {
			return nil, false, false
		}
		whole = w1
		if !whole {
			w2, err2 := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
			if err2 != nil || !cleanBuild {
				return nil, false, false
			}
			whole = w2
		}
		if !whole {
			if curKey, ok := genericMaskedSetKey(mockDb); ok && !integrations.KeptGeneration(curKey) {
				return nil, false, false
			}
			if stMocks, sErr := mockDb.GetStartupMocks(); sErr == nil {
				for _, m := range stMocks {
					addMock(m)
					if !cleanBuild {
						return nil, false, false
					}
				}
			}
			if sesMocks, sesErr := mockDb.GetSessionScopedMocks(); sesErr == nil {
				for _, m := range sesMocks {
					addMock(m)
					if !cleanBuild {
						return nil, false, false
					}
				}
			}
			if filtered, fErr := mockDb.GetPerTestMocksInWindow(); fErr == nil {
				for _, m := range filtered {
					addMock(m)
					if !cleanBuild {
						return nil, false, false
					}
				}
			}
			if echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb); echo != nil && hasScope {
				for _, m := range echo.answeredOwnMocksSnapshot(scopeKey, hasScope) {
					addMock(m)
					if !cleanBuild {
						return nil, false, false
					}
				}
			}
		}
	}
	if !whole && len(extraMocks) <= 256 {
		for _, m := range extraMocks {
			addMock(m)
			if !cleanBuild {
				return nil, false, false
			}
		}
	}
	return hashes, whole, true
}

func getOrBuildTDSHookRecordedValLookup(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	extraMocks []*models.Mock,
) (func(val string) bool, bool) {
	if mockDb != nil {
		if curKey, hasKey := genericMaskedSetKey(mockDb); hasKey && integrations.KeptGeneration(curKey) {
			var st *tdsHookRecordedValState
			if v, kept := integrations.Keep(mockDb, tdsHookRecordedValSlot{}, func() any {
				return &tdsHookRecordedValState{}
			}); kept {
				st, _ = v.(*tdsHookRecordedValState)
			}
			if st != nil {
				for {
					st.mu.Lock()
					if st.built && st.builtKey == curKey && st.hashes != nil {
						h := st.hashes
						st.mu.Unlock()
						return func(val string) bool {
							_, hit := h[genericMaskedClearValHash("", "", val)]
							return hit
						}, true
					}
					if st.failedKey == curKey {
						st.mu.Unlock()
						return nil, false
					}
					if st.building != nil {
						wait := st.building
						st.mu.Unlock()
						select {
						case <-wait:
							continue
						case <-ctx.Done():
							return nil, false
						}
					}
					wait := make(chan struct{})
					st.building = wait
					st.mu.Unlock()

					builtHashes, okBuilt := func() (map[[16]byte]struct{}, bool) {
						armRestage := false
						defer func() {
							st.mu.Lock()
							if st.building == wait {
								st.building = nil
							}
							st.mu.Unlock()
							close(wait)
							if armRestage {
								st.armWhenRestaged(mockDb)
							}
						}()
						hashes, whole, ok := buildTDSHookRecordedValHashes(ctx, mockDb, extraMocks)
						ctxCanceled := ctx != nil && ctx.Err() != nil
						sameGen := false
						if afterKey, hasAfter := genericMaskedSetKey(mockDb); hasAfter && afterKey == curKey && integrations.KeptGeneration(afterKey) {
							sameGen = true
						}
						st.mu.Lock()
						if ok && !ctxCanceled && sameGen && whole {
							st.hashes = hashes
							st.builtKey = curKey
							st.failedKey = 0
							st.built = true
							armRestage = true
						} else if !ok && !ctxCanceled && sameGen {
							st.failedKey = curKey
							armRestage = true
						}
						st.mu.Unlock()
						if ok && !ctxCanceled {
							return hashes, true
						}
						return nil, false
					}()
					if !okBuilt {
						return nil, false
					}
					return func(val string) bool {
						_, hit := builtHashes[genericMaskedClearValHash("", "", val)]
						return hit
					}, true
				}
			}
		}
	}
	hashes, _, ok := buildTDSHookRecordedValHashes(ctx, mockDb, extraMocks)
	if !ok {
		return nil, false
	}
	return func(val string) bool {
		_, hit := hashes[genericMaskedClearValHash("", "", val)]
		return hit
	}, true
}

func newTDSHookRecordedLookup(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	extraMocks []*models.Mock,
) func(val string) bool {
	var once sync.Once
	var lookup func(val string) bool
	return func(val string) bool {
		if len(val) < 6 {
			return false
		}
		once.Do(func() {
			if lk, ok := getOrBuildTDSHookRecordedValLookup(ctx, mockDb, extraMocks); ok && lk != nil {
				lookup = lk
			}
		})
		if lookup != nil {
			return lookup(val)
		}
		return false
	}
}

// genericOpenTestWindowOwnDB forwards MockMemDb and all optional store facets
// (window schedule, ownership, parser keep, inbound origin, owned lister, and
// base unwrapping) to integrations.SelectOwnMaskedShapeFallbackWithLookup and
// integrations.MayServe while treating the currently open test's own
// first-exchange MetadataLifetimeSession mocks (generic/lifetime.go:35-38,419,
// stamped session when a persistent TCP connection outlives test-1, whose
// recorded PlaceOf lies strictly inside the open test's window) as owned and
// not outside-every-test. Startup, gap, and other tests' session mocks are
// never placed in sessionOwn.
type genericOpenTestWindowOwnDB struct {
	integrations.MockMemDb
	sessionOwn map[*models.Mock]struct{}
}

type genericOpenTestWindowOwnDBWithReqRanger struct {
	*genericOpenTestWindowOwnDB
	reqRanger integrations.RecordedSetRequestsOnlyRanger
}

func (w *genericOpenTestWindowOwnDBWithReqRanger) RangeRecordedSetRequestsOnly(self integrations.MockMemDb, kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return w.reqRanger.RangeRecordedSetRequestsOnly(w.MockMemDb, kind, fn)
}

type genericOpenTestWindowOwnDBWithRanger struct {
	*genericOpenTestWindowOwnDB
	ranger integrations.RecordedSetRanger
}

func (w *genericOpenTestWindowOwnDBWithRanger) RangeRecordedSet(kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return w.ranger.RangeRecordedSet(kind, fn)
}

type genericOpenTestWindowOwnDBWithBothRangers struct {
	*genericOpenTestWindowOwnDB
	reqRanger integrations.RecordedSetRequestsOnlyRanger
	ranger    integrations.RecordedSetRanger
}

func (w *genericOpenTestWindowOwnDBWithBothRangers) RangeRecordedSetRequestsOnly(self integrations.MockMemDb, kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return w.reqRanger.RangeRecordedSetRequestsOnly(w.MockMemDb, kind, fn)
}

func (w *genericOpenTestWindowOwnDBWithBothRangers) RangeRecordedSet(kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return w.ranger.RangeRecordedSet(kind, fn)
}

func wrapGenericOpenTestWindowOwnDB(mockDb integrations.MockMemDb, sessionOwn map[*models.Mock]struct{}) integrations.MockMemDb {
	if mockDb == nil || len(sessionOwn) == 0 {
		return mockDb
	}
	base := &genericOpenTestWindowOwnDB{
		MockMemDb:  mockDb,
		sessionOwn: sessionOwn,
	}
	reqR, hasReqR := mockDb.(integrations.RecordedSetRequestsOnlyRanger)
	fullR, hasFullR := mockDb.(integrations.RecordedSetRanger)
	switch {
	case hasReqR && hasFullR:
		return &genericOpenTestWindowOwnDBWithBothRangers{
			genericOpenTestWindowOwnDB: base,
			reqRanger:                  reqR,
			ranger:                     fullR,
		}
	case hasReqR:
		return &genericOpenTestWindowOwnDBWithReqRanger{
			genericOpenTestWindowOwnDB: base,
			reqRanger:                  reqR,
		}
	case hasFullR:
		return &genericOpenTestWindowOwnDBWithRanger{
			genericOpenTestWindowOwnDB: base,
			ranger:                     fullR,
		}
	default:
		return base
	}
}

func (w *genericOpenTestWindowOwnDB) BaseMockDb() integrations.MockMemDb {
	return w.MockMemDb
}

func (*genericOpenTestWindowOwnDB) hasGenericSessionOwnWrapper() {}

func (w *genericOpenTestWindowOwnDB) RootMockMemDb() integrations.MockMemDb {
	if r := unwrapGenericRootDB(w.MockMemDb); r != nil {
		return r
	}
	return w.MockMemDb
}

func (w *genericOpenTestWindowOwnDB) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return integrations.DeliveredPIIMaskedFakes(w.MockMemDb)
}

func (w *genericOpenTestWindowOwnDB) IsOutsideTest() bool {
	return integrations.IsOutsideTest(w.MockMemDb)
}

func (w *genericOpenTestWindowOwnDB) MappedToOtherTest(name string) bool {
	return integrations.MappedToOtherTest(w.MockMemDb, name)
}

func (w *genericOpenTestWindowOwnDB) Spent(mk *models.Mock) bool {
	return isGenericMockAlreadyConsumedInTest(w.MockMemDb, mk)
}

func (w *genericOpenTestWindowOwnDB) IsOutsideEveryTestRecording(mk *models.Mock) bool {
	if _, ok := w.sessionOwn[mk]; ok {
		return false
	}
	return integrations.IsOutsideEveryTestRecording(w.MockMemDb, mk)
}

func (w *genericOpenTestWindowOwnDB) OwnedByOpenTest(mk *models.Mock) bool {
	if _, ok := w.sessionOwn[mk]; ok {
		return true
	}
	return integrations.OwnedByOpenTest(w.MockMemDb, mk)
}

func (w *genericOpenTestWindowOwnDB) CurrentTestWindow() (time.Time, time.Time) {
	if r, ok := w.MockMemDb.(interface{ CurrentTestWindow() (time.Time, time.Time) }); ok && r != nil {
		return r.CurrentTestWindow()
	}
	return time.Time{}, time.Time{}
}

func (w *genericOpenTestWindowOwnDB) WindowSnapshot() models.WindowSnapshot {
	if r, ok := w.MockMemDb.(interface{ WindowSnapshot() models.WindowSnapshot }); ok && r != nil {
		return r.WindowSnapshot()
	}
	return models.WindowSnapshot{}
}

func (w *genericOpenTestWindowOwnDB) HasFirstTestFired() bool {
	if r, ok := w.MockMemDb.(interface{ HasFirstTestFired() bool }); ok && r != nil {
		return r.HasFirstTestFired()
	}
	return false
}

func (w *genericOpenTestWindowOwnDB) RecordedWindowSchedule() *models.WindowSchedule {
	return integrations.RecordedWindowScheduleOf(w.MockMemDb)
}

func (w *genericOpenTestWindowOwnDB) RecordedWindows() *models.WindowSchedule {
	if r, ok := w.MockMemDb.(integrations.RecordedWindowsReader); ok && r != nil {
		return r.RecordedWindows()
	}
	return integrations.RecordedWindowScheduleOf(w.MockMemDb)
}

func (w *genericOpenTestWindowOwnDB) OwnerTestWindow(t time.Time) (models.TestWindow, bool, bool) {
	if wo, ok := w.MockMemDb.(integrations.WindowOwnership); ok && wo != nil {
		return wo.OwnerTestWindow(t)
	}
	return models.TestWindow{}, false, false
}

func (w *genericOpenTestWindowOwnDB) OwnerTestWindowSpan(start, end time.Time) (models.TestWindow, bool) {
	if wo, ok := w.MockMemDb.(integrations.WindowOwnership); ok && wo != nil {
		return wo.OwnerTestWindowSpan(start, end)
	}
	return models.TestWindow{}, false
}

func (w *genericOpenTestWindowOwnDB) EdgeOwnerWindow(m *models.Mock) (models.TestWindow, bool) {
	if wo, ok := w.MockMemDb.(integrations.WindowOwnership); ok && wo != nil {
		return wo.EdgeOwnerWindow(m)
	}
	return models.TestWindow{}, false
}

func (w *genericOpenTestWindowOwnDB) RecordedSetGen() uint64 {
	if g, ok := integrations.RecordedSetGenOf(w.MockMemDb); ok {
		return g
	}
	return 0
}

func (w *genericOpenTestWindowOwnDB) StagingEpoch() uint64 {
	if e, ok := integrations.StagingEpochOf(w.MockMemDb); ok {
		return e
	}
	return 0
}

func (w *genericOpenTestWindowOwnDB) Keep(slot any, mk func() any) (any, bool) {
	return integrations.Keep(w.MockMemDb, slot, mk)
}

func (w *genericOpenTestWindowOwnDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return integrations.InboundOriginOf(w.MockMemDb)
}

func (w *genericOpenTestWindowOwnDB) mergeSessionOwn(base []*models.Mock) []*models.Mock {
	if len(w.sessionOwn) == 0 {
		return base
	}
	seen := make(map[*models.Mock]struct{}, len(base)+len(w.sessionOwn))
	out := make([]*models.Mock, 0, len(base)+len(w.sessionOwn))
	for _, m := range base {
		if m == nil {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	var extras []*models.Mock
	for m := range w.sessionOwn {
		if m == nil {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		extras = append(extras, m)
	}
	if len(extras) > 1 {
		sort.SliceStable(extras, func(i, j int) bool {
			return earlierRecordedGeneric(extras[i], extras[j])
		})
	}
	return append(out, extras...)
}

func (w *genericOpenTestWindowOwnDB) OwnedRecordings() (uint64, []*models.Mock, bool) {
	if ol, ok := w.MockMemDb.(integrations.OwnedLister); ok && ol != nil {
		view, owned, okOwned := ol.OwnedRecordings()
		if okOwned {
			return view, w.mergeSessionOwn(owned), true
		}
	}
	return 0, nil, false
}

func (w *genericOpenTestWindowOwnDB) OpenTestRecordings() []*models.Mock {
	if rp, ok := w.MockMemDb.(interface{ OpenTestRecordings() []*models.Mock }); ok && rp != nil {
		return w.mergeSessionOwn(rp.OpenTestRecordings())
	}
	return w.mergeSessionOwn(nil)
}

func openTestSessionMocksForMaskedFallback(mockDb integrations.MockMemDb) ([]*models.Mock, func(*models.Mock) bool) {
	sv, exact := integrations.SequenceViewOf(mockDb)
	if !exact || sv.Test == "" {
		return nil, nil
	}
	sched := integrations.RecordedWindowScheduleOf(mockDb)
	winStart, winEnd := sv.Start, sv.End
	if (winStart.IsZero() || winEnd.IsZero()) && sched != nil {
		for i := 0; i < sched.Len(); i++ {
			if w := sched.Window(i); w.TestCase == sv.Test {
				winStart, winEnd = w.Start, w.End
				break
			}
		}
	}
	if winStart.IsZero() || winEnd.IsZero() {
		return nil, nil
	}
	qStart := winStart.Add(-models.MockWindowEdgeSkew)
	qEnd := winEnd.Add(models.MockWindowEdgeSkew)
	var session []*models.Mock
	if swr := findSessionWindowReader(mockDb); swr != nil {
		var err error
		session, err = swr.GetSessionMocksInWindow(qStart, qEnd)
		if err != nil {
			return nil, nil
		}
	} else {
		unf, err := mockDb.GetSessionScopedMocks()
		if err != nil {
			return nil, nil
		}
		session = unf
	}
	if len(session) == 0 {
		return nil, nil
	}
	inOpenWindow := func(m *models.Mock) bool {
		if m == nil || m.TestModeInfo.IsFiltered {
			return false
		}
		isSession := m.TestModeInfo.Lifetime == models.LifetimeSession ||
			(m.Spec.Metadata != nil && m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimeSession)
		if !isSession {
			return false
		}
		if integrations.InBackground(mockDb, m.Name) ||
			integrations.IsWorkerScopeMock(mockDb, m.Name) ||
			integrations.MappedToOtherTest(mockDb, m.Name) {
			return false
		}
		if exact && sv.Test != "" && sched != nil {
			return mockInOpenTestWindowWithSched(sv, exact, sched, m)
		}
		place := models.PlaceOf(m)
		if place.IsZero() {
			return false
		}
		return !place.Before(qStart) && !place.After(qEnd)
	}
	return session, inOpenWindow
}

func findSessionWindowReader(db integrations.MockMemDb) integrations.SessionWindowReader {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		if r, ok := cur.(integrations.SessionWindowReader); ok {
			return r
		}
		if u, ok := cur.(genericBaseUnwrapper); ok {
			if next := u.BaseMockDb(); next != nil && !genericDBSame(next, cur) {
				cur = next
				continue
			}
		}
		if u, ok := cur.(genericRootUnwrapper); ok {
			if next := u.RootMockMemDb(); next != nil && !genericDBSame(next, cur) {
				cur = next
				continue
			}
		}
		break
	}
	return nil
}

// tryGenericMaskedOwnFallback implements the shared bounded Tier (c) fallback
// for Generic and SQL Server (TDS) calls after exact matching and delivered-fake
// diff matching miss inside an open test that has already received a masked
// dependency answer:
// - Considers ONLY the open test's own unused recordings of the same call
// shape (same frame count, same TDS packet type / SQL statement skeleton /
// JSON top-level key set / text command verb), in recorded order, each once.
// - Enforces the clear-text ID guard via
// integrations.SelectOwnMaskedShapeFallbackWithLookup (no field-name list).
// - Claims via consumeOwnAndRecordLive so a subsequent equal read hits
// findAnsweredOwnEqual (Door b), and emits RecordUncertainAnswer.
func tryGenericMaskedOwnFallback(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	mockDb integrations.MockMemDb,
) (bool, []models.Payload, error) {
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	if fakes == nil || !fakes.HasAny() || len(reqBuff) == 0 {
		return false, nil, nil
	}
	if integrations.IsOutsideTest(mockDb) || integrations.OutsideTestView(mockDb) {
		return false, nil, nil
	}
	if !genericExactMatching(mockDb) {
		return false, nil, nil
	}

	filtered, err := mockDb.GetPerTestMocksInWindow()
	if err != nil {
		return false, nil, err
	}
	sessionInWin, isSessionOwn := openTestSessionMocksForMaskedFallback(mockDb)
	if len(filtered) == 0 && len(sessionInWin) == 0 {
		return false, nil, nil
	}

	liveRaw := joinGenericFrames(reqBuff)
	_, _, liveIsTDS := reassembleTDSPacket(liveRaw)
	liveShape := genericMaskedShapeOf(len(reqBuff), liveRaw)
	if liveShape == "" {
		return false, nil, nil
	}
	liveJSONKeys, liveIsJSON := genericTopLevelJSONKeys(liveRaw)
	liveIsCmd := strings.HasPrefix(liveShape, "cmd:") || strings.HasPrefix(liveShape, "cmdjson:")

	var ownUnused []*models.Mock
	var sessionOwn map[*models.Mock]struct{}
	seenName := make(map[string]struct{}, len(filtered)+len(sessionInWin))
	seenPtr := make(map[*models.Mock]struct{}, len(filtered)+len(sessionInWin))
	consider := func(m *models.Mock, fromSession bool) {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return
		}
		if _, dup := seenPtr[m]; dup {
			return
		}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return
			}
			seenName[m.Name] = struct{}{}
		}
		seenPtr[m] = struct{}{}
		recFrames := genericMockRequestFrames(m)
		if !liveIsTDS && len(recFrames) != len(reqBuff) {
			return
		}
		recRaw := joinGenericFrames(recFrames)
		if genericMaskedShapeOf(len(recFrames), recRaw) != liveShape {
			return
		}
		if liveIsJSON {
			recKeys, recIsJSON := genericTopLevelJSONKeys(recRaw)
			if !recIsJSON || !genericSortedSubset(liveJSONKeys, recKeys) {
				return
			}
			if !genericMaskedJSONRoutingValuesMatch(fakes, m, liveRaw, recRaw) {
				return
			}
		}
		if liveIsCmd && !genericMaskedCmdStaticTokensMatch(fakes, m, liveRaw, recRaw) {
			return
		}
		if len(extractGenericClearEntries(recRaw)) > maxGenericMaskedClearValPerRec {
			return
		}
		if fromSession {
			if isSessionOwn == nil || !isSessionOwn(m) {
				return
			}
			if isGenericMockAlreadyConsumedInTest(mockDb, m) {
				return
			}
			if sessionOwn == nil {
				sessionOwn = make(map[*models.Mock]struct{}, 2)
			}
			sessionOwn[m] = struct{}{}
			ownUnused = append(ownUnused, m)
			return
		}
		if !integrations.OwnedByOpenTest(mockDb, m) || integrations.IsOutsideEveryTestRecording(mockDb, m) || integrations.MappedToOtherTest(mockDb, m.Name) {
			return
		}
		if isGenericMockAlreadyConsumedInTest(mockDb, m) {
			return
		}
		ownUnused = append(ownUnused, m)
	}
	var openOwnGuard genericOpenOwnGuard
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	for _, m := range filtered {
		if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, baseOpts, nil, m) {
			continue
		}
		if (len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0) &&
			!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, liveRaw, m, filtered, baseOpts) {
			continue
		}
		consider(m, false)
	}
	for _, m := range sessionInWin {
		if openOwnGuard.blocksOwnCandidate(ctx, logger, mockDb, reqBuff, baseOpts, nil, m) {
			continue
		}
		if (len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0) &&
			!genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, liveRaw, m, sessionInWin, baseOpts) {
			continue
		}
		consider(m, true)
	}
	if len(ownUnused) == 0 {
		return false, nil, nil
	}
	if len(sessionOwn) > 0 && len(ownUnused) > 1 {
		sort.SliceStable(ownUnused, func(i, j int) bool {
			ti := models.PlaceOf(ownUnused[i])
			tj := models.PlaceOf(ownUnused[j])
			if !ti.Equal(tj) {
				if ti.IsZero() {
					return false
				}
				if tj.IsZero() {
					return true
				}
				return ti.Before(tj)
			}
			return ownUnused[i].TestModeInfo.SortOrder < ownUnused[j].TestModeInfo.SortOrder
		})
	}

	lookup, okGuard := getOrBuildGenericMaskedClearValLookup(ctx, mockDb, filtered, sessionInWin, liveShape)
	if !okGuard {
		if ctx != nil && ctx.Err() != nil {
			return false, nil, ctx.Err()
		}
		return false, nil, nil
	}
	liveEntries := extractGenericClearEntries(liveRaw)
	if len(liveEntries) > maxGenericMaskedClearValPerRec {
		return false, nil, nil
	}
	if liveIsTDS && hasPayloadHook() {
		if hookRaw, okHook := applyGenericPayloadHook(liveRaw); okHook && !bytes.Equal(hookRaw, liveRaw) {
			liveEntries = append(liveEntries, extractGenericClearEntries(hookRaw)...)
		}
	}

	selectDB := wrapGenericOpenTestWindowOwnDB(mockDb, sessionOwn)
	serving := integrations.ServingIn(ctx, mockDb)
	reqKey := sentKey(reqBuff)
	for len(ownUnused) > 0 {
		picked, ok := integrations.SelectOwnMaskedShapeFallbackWithLookup(
			selectDB,
			liveEntries,
			ownUnused,
			lookup,
			extractGenericClearEntriesFromMock,
		)
		if !ok || picked == nil {
			return false, nil, nil
		}
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		if !genericFinalMayServe(selectDB, picked, reqBuff, ownUnused) {
			next := ownUnused[:0]
			for _, c := range ownUnused {
				if c != picked {
					next = append(next, c)
				}
			}
			ownUnused = next
			continue
		}

		responseMock := make([]models.Payload, len(picked.Spec.GenericResponses))
		copy(responseMock, picked.Spec.GenericResponses)
		updatedMock := *picked
		updatedMock.TestModeInfo.IsFiltered = false
		updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
		if consumeOwnAndRecordLive(serving, mockDb, picked, &updatedMock, false, false, reqBuff, reqKey) {
			stateServed(ctx, picked, reqBuff)
			integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
				Protocol: "generic",
				Kind:     integrations.UncertainKindChangedValue,
				MockName: updatedMock.Name,
				Field:    liveShape,
				Reason:   integrations.UncertainReasonChangingValue,
			})
			if logger != nil {
				logger.Debug("generic masked-answer own fallback matched",
					zap.String("Mock", updatedMock.Name),
					zap.String("shape", liveShape))
			}
			return true, responseMock, nil
		}
		// Another concurrent caller claimed picked first; drop it from
		// ownUnused and retry selection so sibling recordings of the same
		// customer are still served without spurious refusal.
		next := ownUnused[:0]
		for _, c := range ownUnused {
			if c != picked {
				next = append(next, c)
			}
		}
		ownUnused = next
	}
	return false, nil, nil
}

func isGenericMockAlreadyConsumedInTest(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil {
		return true
	}
	if sr, ok := mockDb.(integrations.SpentReader); ok && sr.Spent(m) {
		return true
	}
	if st, epoch, _, _ := getGenericDynamicEcho(mockDb); st != nil && m.Name != "" {
		if st.isWholeOwnConsumed(epoch, m.Name) {
			return true
		}
	}
	return false
}

func genericMockRequestFrames(m *models.Mock) [][]byte {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
		return nil
	}
	var frames [][]byte
	for i := range m.Spec.GenericRequests {
		for j := range m.Spec.GenericRequests[i].Message {
			frames = append(frames, decodeGenericPayloadBytes(m.Spec.GenericRequests[i].Message[j]))
		}
	}
	return frames
}

func decodeGenericPayloadBytes(msg models.OutputBinary) []byte {
	if msg.Type == "binary" || msg.Type == "base64" {
		if b, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
			return b
		}
	}
	return []byte(msg.Data)
}

func joinGenericFrames(frames [][]byte) []byte {
	if len(frames) == 1 {
		return frames[0]
	}
	total := 0
	for _, f := range frames {
		total += len(f)
	}
	out := make([]byte, 0, total)
	for _, f := range frames {
		out = append(out, f...)
	}
	return out
}

func genericMaskedShapeOf(frameCount int, raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	// MS-TDS SQL Batch (0x01) or RPC Request (0x03), single- or multi-packet,
	// accepting pooled connection reset status bits via reassembleTDSPacket.
	if pktType, payload, ok := reassembleTDSPacket(raw); ok {
		if pktType == 0x03 {
			if rpc, okRPC := parseTDSRPCRequest(payload); okRPC {
				return tdsRPCShapeKey(rpc)
			}
			// Fail closed on unparseable TDS RPC payloads rather than bucketing
			// arbitrary binary RPC calls without parameter-level ID guards.
			return ""
		}
		if sqlText := extractTDSSQLTextFromPayload(payload); sqlText != "" {
			return fmt.Sprintf("tds:1:%s", genericSQLSkeleton(normalizeTDSSQLForMatch(sqlText)))
		}
		return ""
	}
	// Fallback for minimal synthetic TDS 0x01 packets shorter than 16 bytes.
	if len(raw) >= 8 && raw[0] == 0x01 && (raw[1]&^0x1b) == 0 {
		if sqlText := extractTDSSQLText(raw); sqlText != "" {
			return fmt.Sprintf("tds:1:%s", genericSQLSkeleton(normalizeTDSSQLForMatch(sqlText)))
		}
		return ""
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		if _, ok := genericTopLevelJSONKeys(trimmed); ok {
			return fmt.Sprintf("json:%d", frameCount)
		}
	}
	if !isGenericPrintableText(trimmed) {
		// Fail closed on opaque non-TDS binary frames so distinct binary
		// operations sharing a leading framing byte never collide.
		return ""
	}
	s := string(trimmed)
	if upper := strings.ToUpper(s); strings.HasPrefix(upper, "SELECT ") ||
		strings.HasPrefix(upper, "INSERT ") ||
		strings.HasPrefix(upper, "UPDATE ") ||
		strings.HasPrefix(upper, "DELETE ") {
		return fmt.Sprintf("sql:%d:%s", frameCount, genericSQLSkeleton(s))
	}
	// Command-prefixed JSON payload (e.g. `WRITE sms {"customer":...}`) uses a
	// dedicated shape key based on the command prefix so spaces inside JSON
	// values never shift the token count.
	if prefix, _, okJSON := splitGenericCmdEmbeddedJSON(trimmed); okJSON {
		fields := strings.Fields(string(prefix))
		if len(fields) > 0 {
			return fmt.Sprintf("cmdjson:%d:%s:%d", frameCount, strings.ToUpper(fields[0]), len(fields))
		}
	}
	// Plain text protocol command (first line verb + field count; static
	// tokens/route segments are verified literally by
	// genericMaskedCmdStaticTokensMatch).
	line := s
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = line[:nl]
	}
	fields := strings.Fields(line)
	if len(fields) > 0 {
		return fmt.Sprintf("cmd:%d:%s:%d", frameCount, strings.ToUpper(fields[0]), len(fields))
	}
	return ""
}

// splitGenericCmdEmbeddedJSON splits a single-line command-prefixed JSON call
// such as `WRITE sms {"customer":"A","last4":"1111"}` into its command prefix
// and valid JSON tail. Returns ok=false when the call starts directly with JSON
// or has no valid JSON tail.
func splitGenericCmdEmbeddedJSON(trimmed []byte) (prefix []byte, jsonTail []byte, ok bool) {
	if len(trimmed) < 3 || trimmed[0] == '{' || trimmed[0] == '[' {
		return nil, nil, false
	}
	idx := bytes.IndexAny(trimmed, "{[")
	if idx <= 0 {
		return nil, nil, false
	}
	pre := bytes.TrimSpace(trimmed[:idx])
	if len(pre) == 0 || bytes.ContainsAny(pre, "\r\n") {
		return nil, nil, false
	}
	tail := bytes.TrimSpace(trimmed[idx:])
	if len(tail) < 2 || !json.Valid(tail) {
		return nil, nil, false
	}
	return pre, tail, true
}

func genericFallbackValueAllowedToDiffer(
	fakes *mocknoise.DeliveredFakes,
	m *models.Mock,
	nc *util.NoiseChecker,
	recVal, liveVal string,
) bool {
	if recVal == liveVal {
		return true
	}
	if fakes != nil {
		if (liveVal != "" && fakes.ContainsLiveFake(liveVal)) ||
			fakes.MatchDiff(recVal, liveVal, m) {
			return true
		}
	}
	if recVal != "" && mocknoise.MockMatchesRecordedFake(m, recVal) {
		return true
	}
	if nc != nil && recVal != "" && (nc.IsNoisy(recVal) || nc.IsNoisyWithin(recVal)) {
		return true
	}
	if m != nil && mocknoise.HasMaskedValues(m) {
		rpm := mocknoise.NewRequestPlaceMatcher(m)
		if rpm.IsPlaceMasked("", recVal) {
			return true
		}
	}
	if (dynamicval.IsUUID(recVal) && dynamicval.IsUUID(liveVal)) ||
		(isGenericSlotDate(recVal) && isGenericSlotDate(liveVal)) {
		return true
	}
	return false
}

func genericMaskedCmdStaticTokensMatch(
	fakes *mocknoise.DeliveredFakes,
	m *models.Mock,
	liveRaw, recRaw []byte,
) bool {
	var nc *util.NoiseChecker
	if m != nil && len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	if lPre, lJSON, okL := splitGenericCmdEmbeddedJSON(bytes.TrimSpace(liveRaw)); okL {
		rPre, rJSON, okR := splitGenericCmdEmbeddedJSON(bytes.TrimSpace(recRaw))
		if !okR {
			return false
		}
		liveF := strings.Fields(string(lPre))
		recF := strings.Fields(string(rPre))
		if len(liveF) == 0 || len(liveF) != len(recF) || !strings.EqualFold(liveF[0], recF[0]) {
			return false
		}
		for i := 1; i < len(liveF); i++ {
			lt, rt := liveF[i], recF[i]
			if lt == rt {
				continue
			}
			if lk, lv, okKV := splitGenericKVToken(lt); okKV {
				rk, rv, okRKV := splitGenericKVToken(rt)
				if !okRKV || lk != rk || !genericFallbackPathOrTokenMatch(fakes, m, nc, rv, lv) {
					return false
				}
				continue
			}
			if !genericFallbackPathOrTokenMatch(fakes, m, nc, rt, lt) {
				return false
			}
		}
		if lJSON[0] == '{' && rJSON[0] == '{' {
			return genericMaskedJSONRoutingValuesMatch(fakes, m, lJSON, rJSON)
		}
		return lJSON[0] == rJSON[0]
	}
	firstLineFields := func(raw []byte) []string {
		s := string(bytes.TrimSpace(raw))
		if nl := strings.IndexAny(s, "\r\n"); nl >= 0 {
			s = s[:nl]
		}
		return strings.Fields(s)
	}
	liveF := firstLineFields(liveRaw)
	recF := firstLineFields(recRaw)
	if len(liveF) == 0 || len(liveF) != len(recF) {
		return false
	}
	if !strings.EqualFold(liveF[0], recF[0]) {
		return false
	}
	for i := 1; i < len(liveF); i++ {
		lt, rt := liveF[i], recF[i]
		if lt == rt {
			continue
		}
		// Embedded JSON body token is validated by JSON/clear-ID rules.
		if strings.HasPrefix(lt, "{") && strings.HasPrefix(rt, "{") {
			if !genericMaskedJSONRoutingValuesMatch(fakes, m, []byte(lt), []byte(rt)) {
				return false
			}
			continue
		}
		// Key=Value tokens must preserve identical static key names; their
		// value part may differ only when allowed (fake/UUID/date/masked).
		if lk, lv, okL := splitGenericKVToken(lt); okL {
			rk, rv, okR := splitGenericKVToken(rt)
			if !okR || lk != rk {
				return false
			}
			if !genericFallbackPathOrTokenMatch(fakes, m, nc, rv, lv) {
				return false
			}
			continue
		}
		if !genericFallbackPathOrTokenMatch(fakes, m, nc, rt, lt) {
			return false
		}
	}
	return true
}

func genericFallbackPathOrTokenMatch(
	fakes *mocknoise.DeliveredFakes,
	m *models.Mock,
	nc *util.NoiseChecker,
	recTok, liveTok string,
) bool {
	if recTok == liveTok {
		return true
	}
	// Slash-delimited route/path tokens (e.g. /v1/health vs /v1/profile,
	// /users/<fake>/orders vs /users/<fake>/invoices) must be compared
	// segment-by-segment BEFORE whole-token fake checks so an embedded fake
	// in one segment never excuses a differing static route segment.
	if strings.ContainsRune(recTok, '/') || strings.ContainsRune(liveTok, '/') {
		rSegs := strings.Split(recTok, "/")
		lSegs := strings.Split(liveTok, "/")
		if len(rSegs) != len(lSegs) {
			return false
		}
		for j := range rSegs {
			if rSegs[j] == lSegs[j] {
				continue
			}
			if !genericFallbackValueAllowedToDiffer(fakes, m, nc, rSegs[j], lSegs[j]) {
				return false
			}
		}
		return true
	}
	return genericFallbackValueAllowedToDiffer(fakes, m, nc, recTok, liveTok)
}

func isGenericStaticRoutingJSONKey(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "method", "action", "op", "operation", "command", "cmd",
		"table", "collection", "topic", "queue", "endpoint", "route",
		"path", "resource", "entity", "type", "kind", "target",
		"service", "rpc", "procedure", "proc", "bucket", "index",
		"namespace", "db", "database", "schema":
		return true
	}
	return false
}

func genericMaskedJSONRoutingValuesMatch(
	fakes *mocknoise.DeliveredFakes,
	m *models.Mock,
	liveRaw, recRaw []byte,
) bool {
	var liveObj, recObj map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(liveRaw), &liveObj); err != nil {
		return false
	}
	if err := json.Unmarshal(bytes.TrimSpace(recRaw), &recObj); err != nil {
		return false
	}
	var nc *util.NoiseChecker
	if m != nil && len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	for k, lv := range liveObj {
		if !isGenericStaticRoutingJSONKey(k) {
			continue
		}
		rv, ok := recObj[k]
		if !ok {
			return false
		}
		ls, okL := lv.(string)
		rs, okR := rv.(string)
		if !okL || !okR {
			if fmt.Sprintf("%v", lv) != fmt.Sprintf("%v", rv) {
				return false
			}
			continue
		}
		if !genericFallbackPathOrTokenMatch(fakes, m, nc, rs, ls) {
			return false
		}
	}
	return true
}

func genericTopLevelJSONKeys(raw []byte) ([]string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, true
}

func genericSortedSubset(sub, sup []string) bool {
	if len(sub) > len(sup) {
		return false
	}
	i, j := 0, 0
	for i < len(sub) && j < len(sup) {
		if sub[i] == sup[j] {
			i++
			j++
		} else if sub[i] > sup[j] {
			j++
		} else {
			return false
		}
	}
	return i == len(sub)
}

func extractTDSSQLText(raw []byte) string {
	if len(raw) <= 8 {
		return ""
	}
	payload := raw[8:]
	// Skip ALL_HEADERS block (SQL Server 2005+ SQL Batch/RPC starts with 4-byte total length).
	if len(payload) >= 4 {
		allHdrLen := int(binary.LittleEndian.Uint32(payload[:4]))
		if allHdrLen >= 4 && allHdrLen < len(payload) {
			payload = payload[allHdrLen:]
		}
	}
	if len(payload) < 2 {
		return ""
	}
	// Decode UTF-16LE into UTF-8.
	n := len(payload) / 2
	u16 := make([]uint16, 0, n)
	for i := 0; i+1 < len(payload); i += 2 {
		v := binary.LittleEndian.Uint16(payload[i : i+2])
		if v == 0 {
			continue
		}
		u16 = append(u16, v)
	}
	return strings.TrimSpace(string(utf16.Decode(u16)))
}

func genericSQLSkeleton(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	n := len(sql)
	for i := 0; i < n; i++ {
		c := sql[i]
		if c == '\'' {
			b.WriteByte('?')
			j := i + 1
			for j < n {
				if sql[j] == '\'' {
					if j+1 < n && sql[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			i = j
			continue
		}
		if (c == 'N' || c == 'n') && i+4 <= n && strings.EqualFold(sql[i:i+4], "NULL") &&
			(i == 0 || !isGenericSQLIdent(sql[i-1])) &&
			(i+4 == n || !isGenericSQLIdent(sql[i+4])) {
			// Normalize standalone SQL NULL to '?' so SET col=NULL matches
			// recorded SET col='value' in the same statement shape.
			b.WriteByte('?')
			i += 3
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isGenericSQLIdent(sql[i-1])) {
			j := i + 1
			for j < n && ((sql[j] >= '0' && sql[j] <= '9') || sql[j] == '.') {
				j++
			}
			if j == n || !isGenericSQLIdent(sql[j]) {
				b.WriteByte('?')
				i = j - 1
				continue
			}
		}
		if c >= 'A' && c <= 'Z' {
			b.WriteByte(c + ('a' - 'A'))
		} else if c == '\t' || c == '\n' || c == '\r' {
			b.WriteByte(' ')
		} else {
			b.WriteByte(c)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func isGenericSQLIdent(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '@'
}

func extractGenericClearEntriesFromMock(m *models.Mock) []integrations.ClearIDEntry {
	if m == nil {
		return nil
	}
	return extractGenericClearEntries(joinGenericFrames(genericMockRequestFrames(m)))
}

func tdsRPCShapeKey(rpc tdsRPCRequest) string {
	switch rpc.procID {
	case 10: // sp_executesql(stmt, decls, boundParams...)
		// Omit driver-generated parameter type declarations (decls) from the
		// shape key: drivers like go-mssqldb declare a NULL parameter with a
		// placeholder SQL type (e.g. nvarchar(1) or varbinary(1)) that differs
		// from the non-NULL recorded declaration (e.g. bit or uniqueidentifier)
		// for the exact same SQL statement and parameter count.
		var stmt string
		if len(rpc.params) > 0 && !rpc.params[0].isNull {
			stmt = genericSQLSkeleton(normalizeTDSSQLForMatch(rpc.params[0].val))
		}
		if stmt == "" {
			return ""
		}
		return fmt.Sprintf("tds_rpc:10:%s|%d", stmt, len(rpc.params))
	case 11, 13: // sp_prepare / sp_prepexec(handle, decls, stmt, boundParams...)
		var stmt string
		if len(rpc.params) > 2 && !rpc.params[2].isNull {
			stmt = genericSQLSkeleton(normalizeTDSSQLForMatch(rpc.params[2].val))
		}
		if stmt == "" {
			return ""
		}
		return fmt.Sprintf("tds_rpc:%d:%s|%d", rpc.procID, stmt, len(rpc.params))
	case 12: // sp_execute(handle, boundParams...): fail closed without known SQL
		return ""
	default:
		name := strings.ToLower(strings.TrimSpace(rpc.procName))
		if rpc.procID == 0 && name == "" {
			return ""
		}
		return fmt.Sprintf("tds_rpc:%d:%s:%d", rpc.procID, name, len(rpc.params))
	}
}

func extractTDSSQLBatchClearEntries(sql, fallbackPrefix string) []integrations.ClearIDEntry {
	toks, ok := tokenizeTDSSQL(sql)
	if !ok {
		lits := extractGenericSQLLiterals(sql)
		if fallbackPrefix == "" {
			return lits
		}
		for i := range lits {
			lits[i].Field = fallbackPrefix + lits[i].Field
		}
		return lits
	}
	_, tokCols := extractTDSSQLParamColumnMap(toks)
	var out []integrations.ClearIDEntry
	idx := 0
	for i, tok := range toks {
		switch tok.kind {
		case tdsSQLTokString:
			val := unquoteTDSSQLString(tok.text)
			field := fmt.Sprintf("%slit.%d", fallbackPrefix, idx)
			if col := tokCols[i]; col != "" {
				field = "body." + strings.ToLower(col)
			}
			idx++
			if val != "" {
				out = append(out, integrations.ClearIDEntry{Field: field, Value: val})
			}
		case tdsSQLTokWord:
			if strings.EqualFold(tok.text, "NULL") {
				idx++
				continue
			}
			if isTDSSQLNumericLiteral(tok.text) {
				field := fmt.Sprintf("%slit.%d", fallbackPrefix, idx)
				if col := tokCols[i]; col != "" {
					field = "body." + strings.ToLower(col)
				}
				idx++
				out = append(out, integrations.ClearIDEntry{Field: field, Value: tok.text})
			}
		}
	}
	return out
}

func extractTDSRPCClearEntries(rpc tdsRPCRequest) []integrations.ClearIDEntry {
	startIdx := 0
	var stmt, decl string
	switch rpc.procID {
	case 10: // sp_executesql: params[0]=stmt, params[1]=decls
		startIdx = 2
		if len(rpc.params) > 0 && !rpc.params[0].isNull {
			stmt = rpc.params[0].val
		}
		if len(rpc.params) > 1 && !rpc.params[1].isNull {
			decl = rpc.params[1].val
		}
	case 11, 13: // sp_prepare / sp_prepexec: params[0]=handle, params[1]=decls, params[2]=stmt
		startIdx = 3
		if len(rpc.params) > 1 && !rpc.params[1].isNull {
			decl = rpc.params[1].val
		}
		if len(rpc.params) > 2 && !rpc.params[2].isNull {
			stmt = rpc.params[2].val
		}
	case 12: // sp_execute: params[0]=handle
		startIdx = 1
	}
	var paramCols map[string]string
	var declNames []string
	var out []integrations.ClearIDEntry
	if stmt != "" {
		normStmt := normalizeTDSSQLForMatch(stmt)
		if toks, okTok := tokenizeTDSSQL(normStmt); okTok {
			paramCols, _ = extractTDSSQLParamColumnMap(toks)
		}
		out = append(out, extractTDSSQLBatchClearEntries(normStmt, "tds.sql.")...)
	}
	if decl != "" {
		declNames = parseTDSParamDeclNames(decl)
	}
	if startIdx >= len(rpc.params) {
		return out
	}
	for i := startIdx; i < len(rpc.params); i++ {
		p := rpc.params[i]
		if p.isNull || p.val == "" {
			continue
		}
		pKey := strings.ToLower(strings.TrimPrefix(p.name, "@"))
		if pKey == "" && i >= startIdx && i-startIdx < len(declNames) {
			pKey = strings.ToLower(strings.TrimPrefix(declNames[i-startIdx], "@"))
		}
		col := paramCols[pKey]
		field := fmt.Sprintf("tds.param.%d", i)
		if col != "" {
			field = "body." + strings.ToLower(col)
		} else if p.name != "" {
			field = "tds.param." + strings.ToLower(p.name)
		} else if pKey != "" {
			field = "tds.param.@" + pKey
		}
		if col == "" {
			trimmed := bytes.TrimSpace([]byte(p.val))
			if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
				var doc any
				dec := json.NewDecoder(bytes.NewReader(trimmed))
				dec.UseNumber()
				if err := dec.Decode(&doc); err == nil {
					prefix := pKey
					if prefix == "" {
						prefix = field
					}
					beforeLen := len(out)
					out = collectGenericJSONEntries(out, prefix, doc, 0)
					if len(out) > beforeLen {
						continue
					}
				}
			}
		}
		out = append(out, integrations.ClearIDEntry{Field: field, Value: p.val})
	}
	return out
}

func extractTDSSQLTextFromPayload(payload []byte) string {
	body := skipTDSAllHeaders(payload)
	if len(body) < 2 {
		return ""
	}
	if s, ok := decodeUTF16LEString(body); ok {
		return strings.TrimSpace(s)
	}
	n := len(body) / 2
	u16 := make([]uint16, 0, n)
	for i := 0; i+1 < len(body); i += 2 {
		v := binary.LittleEndian.Uint16(body[i : i+2])
		if v == 0 {
			continue
		}
		u16 = append(u16, v)
	}
	return strings.TrimSpace(string(utf16.Decode(u16)))
}

func extractGenericClearEntries(raw []byte) []integrations.ClearIDEntry {
	if len(raw) == 0 {
		return nil
	}
	if pktType, payload, ok := reassembleTDSPacket(raw); ok {
		if pktType == 0x03 {
			if rpc, okRPC := parseTDSRPCRequest(payload); okRPC {
				return extractTDSRPCClearEntries(rpc)
			}
			return nil
		}
		if sqlText := extractTDSSQLTextFromPayload(payload); sqlText != "" {
			return extractTDSSQLBatchClearEntries(normalizeTDSSQLForMatch(sqlText), "")
		}
	}
	if len(raw) >= 8 && raw[0] == 0x01 && (raw[1]&^0x1b) == 0 {
		if sqlText := extractTDSSQLText(raw); sqlText != "" {
			return extractTDSSQLBatchClearEntries(normalizeTDSSQLForMatch(sqlText), "")
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		var doc any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&doc); err == nil {
			return collectGenericJSONEntries(nil, "body", doc, 0)
		}
	}
	textBytes := bytes.TrimRight(trimmed, "\x00")
	if !isPrintableGenericClearText(textBytes) {
		return nil
	}
	s := string(textBytes)
	if upper := strings.ToUpper(s); strings.HasPrefix(upper, "SELECT ") ||
		strings.HasPrefix(upper, "INSERT ") ||
		strings.HasPrefix(upper, "UPDATE ") ||
		strings.HasPrefix(upper, "DELETE ") {
		return extractTDSSQLBatchClearEntries(s, "")
	}
	if prefix, jsonTail, okJSON := splitGenericCmdEmbeddedJSON(trimmed); okJSON {
		fields := strings.Fields(string(prefix))
		out := make([]integrations.ClearIDEntry, 0, len(fields)+8)
		for i, f := range fields {
			if f == "" {
				continue
			}
			if k, v, okKV := splitGenericKVToken(f); okKV && v != "" {
				out = append(out, integrations.ClearIDEntry{Field: "kv." + k, Value: v})
			} else {
				out = append(out, integrations.ClearIDEntry{Field: fmt.Sprintf("tok.%d", i), Value: f})
			}
		}
		var doc any
		dec := json.NewDecoder(bytes.NewReader(jsonTail))
		dec.UseNumber()
		if err := dec.Decode(&doc); err == nil {
			out = collectGenericJSONEntries(out, "body", doc, 0)
		}
		return out
	}
	fields := strings.Fields(s)
	out := make([]integrations.ClearIDEntry, 0, len(fields))
	for i, f := range fields {
		if f == "" {
			continue
		}
		if k, v, okKV := splitGenericKVToken(f); okKV && v != "" {
			out = append(out, integrations.ClearIDEntry{Field: "kv." + k, Value: v})
		} else {
			out = append(out, integrations.ClearIDEntry{Field: fmt.Sprintf("tok.%d", i), Value: f})
		}
	}
	return out
}

func extractGenericSQLLiterals(sql string) []integrations.ClearIDEntry {
	var out []integrations.ClearIDEntry
	idx := 0
	n := len(sql)
	for i := 0; i < n; i++ {
		c := sql[i]
		if c == '\'' {
			j := i + 1
			var b strings.Builder
			for j < n {
				if sql[j] == '\'' {
					if j+1 < n && sql[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(sql[j])
				j++
			}
			if val := b.String(); val != "" {
				out = append(out, integrations.ClearIDEntry{Field: fmt.Sprintf("lit.%d", idx), Value: val})
			}
			idx++
			i = j
			continue
		}
		if (c == 'N' || c == 'n') && i+4 <= n && strings.EqualFold(sql[i:i+4], "NULL") &&
			(i == 0 || !isGenericSQLIdent(sql[i-1])) &&
			(i+4 == n || !isGenericSQLIdent(sql[i+4])) {
			// Advance positional literal index for SQL NULL without emitting a
			// clear-text requirement so later literal positions (e.g. WHERE id=99)
			// never shift onto an earlier slot.
			idx++
			i += 3
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isGenericSQLIdent(sql[i-1])) {
			j := i + 1
			for j < n && ((sql[j] >= '0' && sql[j] <= '9') || sql[j] == '.') {
				j++
			}
			if j == n || !isGenericSQLIdent(sql[j]) {
				out = append(out, integrations.ClearIDEntry{Field: fmt.Sprintf("lit.%d", idx), Value: sql[i:j]})
				idx++
				i = j - 1
			}
		}
	}
	return out
}

func collectGenericJSONEntries(out []integrations.ClearIDEntry, prefix string, v any, depth int) []integrations.ClearIDEntry {
	if depth > 4 || v == nil {
		return out
	}
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			out = collectGenericJSONEntries(out, prefix+"."+k, val, depth+1)
		}
	case []any:
		limit := len(x)
		if limit > 64 {
			limit = 64
		}
		for i := 0; i < limit; i++ {
			out = collectGenericJSONEntries(out, prefix+"[]", x[i], depth+1)
		}
	case string:
		if x != "" {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: x})
		}
	case json.Number:
		if s := x.String(); s != "" {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: s})
		}
	case float64:
		out = append(out, integrations.ClearIDEntry{Field: prefix, Value: fmt.Sprintf("%g", x)})
	case bool:
		if x {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: "true"})
		} else {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: "false"})
		}
	}
	return out
}

func isPrintableGenericClearText(b []byte) bool {
	if len(b) == 0 || !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' {
			return false
		}
		if c == 0x7f {
			return false
		}
	}
	return true
}
