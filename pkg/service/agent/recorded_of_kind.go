package agent

import (
	"fmt"
	"strings"
	"sync"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// readKindFromDisk points the proxy's reads of the staged set's recordings of
// a kind (SetRecordedOfKind) at the on-disk store at every staging, under
// either switch: a test's own are on disk until it opens, and a parser that
// holds a call until a later window serves it holds it only while the set
// still holds an unserved recording of it
// (integrations.UnservedRecordingFinder), those on disk too. A set kept all
// resident sets none for SetRecordedOfKind, while SetRecordedAll always
// supplies the complete staged set (both resident and on-disk, every kind)
// for set-wide origin indexing.
func (a *Agent) readKindFromDisk() {
	if rs, ok := a.Proxy.(coreAgent.AppStartRecordingSourceSetter); ok {
		_ = rs.SetAppStartRecordingSource(a.recordedSetByKeysSource())
	}
	type recordedByKeysFilteredReqOnlySetter interface {
		SetRecordedByKeysFilteredRequestsOnly(src proxyPkg.RecordedByKeysFilteredRequestsOnlySource) error
	}
	if rkfro, ok := a.Proxy.(recordedByKeysFilteredReqOnlySetter); ok {
		_ = rkfro.SetRecordedByKeysFilteredRequestsOnly(a.recordedSetByKeysFilteredRequestsOnlySource())
	}
	if ds, ok := a.Proxy.(coreAgent.AppStartDiskSourceSetter); ok {
		src, allOnDisk := a.appStartDiskSource()
		_ = ds.SetAppStartDiskSource(src, allOnDisk)
	}
	type appStartDiskMetaSourceSetter interface {
		SetAppStartDiskMetaSource(src proxyPkg.AppStartDiskMetaSource, allStagedOnDisk bool) error
	}
	if dms, ok := a.Proxy.(appStartDiskMetaSourceSetter); ok {
		src, allOnDisk := a.appStartDiskMetaSource()
		_ = dms.SetAppStartDiskMetaSource(src, allOnDisk)
	}
	if rk, ok := a.Proxy.(coreAgent.RecordedOfKindSetter); ok {
		_ = rk.SetRecordedOfKind(a.diskRecordedOfKind())
	}
	if rkr, ok := a.Proxy.(coreAgent.RecordedOfKindRequestsOnlySetter); ok {
		_ = rkr.SetRecordedOfKindRequestsOnly(a.diskRecordedOfKindRequestsOnly())
	}
	type recordedOfKindFilteredSetter interface {
		SetRecordedOfKindFiltered(src proxyPkg.RecordedOfKindFilteredSource) error
	}
	if rkf, ok := a.Proxy.(recordedOfKindFilteredSetter); ok {
		_ = rkf.SetRecordedOfKindFiltered(a.diskRecordedOfKindFiltered())
	}
	type recordedOfKindPinnedSetter interface {
		SetRecordedOfKindPinned(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error)) error
	}
	if rkp, ok := a.Proxy.(recordedOfKindPinnedSetter); ok {
		_ = rkp.SetRecordedOfKindPinned(a.diskRecordedOfKindPinned())
	}
	type recordedByNameSetter interface {
		SetRecordedByName(src func(name string) (*models.Mock, error)) error
	}
	if rbn, ok := a.Proxy.(recordedByNameSetter); ok {
		_ = rbn.SetRecordedByName(a.diskRecordedByName())
	}
	type recordedHTTPWordSkelSetter interface {
		SetRecordedHTTPWordSkel(src proxyPkg.RecordedHTTPWordSkelSource) error
	}
	if rhws, ok := a.Proxy.(recordedHTTPWordSkelSetter); ok {
		_ = rhws.SetRecordedHTTPWordSkel(a.diskRecordedHTTPWordSkel())
	}
	if ra, ok := a.Proxy.(coreAgent.RecordedAllSetter); ok {
		_ = ra.SetRecordedAll(a.allRecordedForOriginIndex())
	}
	if rar, ok := a.Proxy.(coreAgent.RecordedAllRequestsOnlySetter); ok {
		_ = rar.SetRecordedAllRequestsOnly(a.allRecordedRequestsOnly())
	}
	if po, ok := a.Proxy.(coreAgent.PrebuiltOriginIndexSetter); ok {
		_ = po.SetPrebuiltOriginIndex(a.prebuiltOriginIndex())
	}
	if cs, ok := a.Proxy.(coreAgent.ColdCacheSourceSetter); ok {
		_ = cs.SetColdCacheSource(a.coldCacheSource())
	}
	a.propagateGlobalPoolMeta()
}

// propagateGlobalPoolMeta merges WindowIngestAccumulator metadata across BOTH
// on-disk stores (diskMocks, unfilteredDisk) and any resident off-disk slices
// (filtered, unfiltered) once per ClientMockStorage and installs the
// authoritative whole-set metadata on the proxy so HTTP O(1) guards never
// treat a single disk store as the complete recorded set.
func (a *Agent) propagateGlobalPoolMeta() {
	type recordedSetGlobalMetaSetter interface {
		SetRecordedSetGlobalMeta(meta map[models.Kind]any) error
	}
	gm, ok := a.Proxy.(recordedSetGlobalMetaSetter)
	if !ok {
		return
	}
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		_ = gm.SetRecordedSetGlobalMeta(nil)
		return
	}
	storage, _ := v.(*ClientMockStorage)
	if storage == nil {
		_ = gm.SetRecordedSetGlobalMeta(nil)
		return
	}
	storage.globalPoolMetaOnce.Do(func() {
		storage.mu.RLock()
		disk := storage.diskMocks
		unfDisk := storage.unfilteredDisk
		resFiltered := storage.filtered
		resUnfiltered := storage.unfiltered
		storage.mu.RUnlock()
		storage.globalPoolMeta = proxyPkg.MergeDiskStoresGlobalPoolMeta(
			[]*proxyPkg.DiskMocks{disk, unfDisk},
			resFiltered, resUnfiltered,
		)
	})
	_ = gm.SetRecordedSetGlobalMeta(storage.globalPoolMeta)
}

// propagateStatedKinds forwards the set's stated-lifetime mock kinds from both
// on-disk stores (diskMocks, unfilteredDisk) and any resident slices to the
// proxy after SetMocksWithWindow/SetMocks completes. Exact-staging subsetting
// can leave stated-lifetime mocks off-heap on DiskMocks without engaging an
// UnfilteredWindow; propagating StatedKinds keeps MockManager.StatesLifetimes
// accurate for every test in the set, including unmapped tests that miss before
// any stated-lifetime owner test opens.
func (a *Agent) propagateStatedKinds() {
	sk, ok := a.Proxy.(coreAgent.StatedKindsSetter)
	if !ok {
		return
	}
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		return
	}
	storage, _ := v.(*ClientMockStorage)
	if storage == nil {
		return
	}
	storage.mu.RLock()
	disk := storage.diskMocks
	unfDisk := storage.unfilteredDisk
	resFiltered := storage.filtered
	resUnfiltered := storage.unfiltered
	storage.mu.RUnlock()

	var stated map[models.Kind]bool
	mergeMap := func(m map[models.Kind]bool) {
		for k, yes := range m {
			if !yes {
				continue
			}
			if stated == nil {
				stated = make(map[models.Kind]bool, len(m))
			}
			stated[k] = true
		}
	}
	if disk != nil {
		mergeMap(disk.StatedKinds())
	}
	if unfDisk != nil {
		mergeMap(unfDisk.StatedKinds())
	}
	for _, list := range [][]*models.Mock{resFiltered, resUnfiltered} {
		for _, mk := range list {
			if mk != nil && mk.StatesLifetime() {
				if stated == nil {
					stated = make(map[models.Kind]bool)
				}
				stated[mk.Kind] = true
			}
		}
	}
	if len(stated) > 0 {
		_ = sk.NoteStatedKinds(stated)
	}
	a.propagateGlobalPoolMeta()
}

// prebuiltOriginIndex returns the frozen set-wide origin index pre-built while
// recordings passed decoded through ingest. Returns nil when no pre-built
// index exists for the current storage so callers fall back cleanly to
// RangeAllRecordedSetRequestsOnly.
func (a *Agent) prebuiltOriginIndex() func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		return nil
	}
	storage, _ := v.(*ClientMockStorage)
	if storage == nil {
		return nil
	}
	storage.mu.RLock()
	snap := storage.originIdx
	storage.mu.RUnlock()
	if snap == nil {
		return nil
	}
	return func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
		if !snap.Ready() || snap.Incomplete() {
			if snap != nil && snap.BudgetExceeded() {
				return snap, integrations.PrebuiltOriginIndexIncomplete
			}
			return nil, integrations.PrebuiltOriginIndexIncomplete
		}
		return snap, integrations.PrebuiltOriginIndexReady
	}
}

// coldCacheSource returns a key-indexed metadata reader over the complete
// staged set (on-disk stores via DiskMocks.RangeKeysMeta with zero body
// decoding, plus any resident mocks in ClientMockStorage indexed lazily once).
// Returns nil if no ClientMockStorage has been stored yet.
func (a *Agent) coldCacheSource() coreAgent.ColdCacheSource {
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		return nil
	}
	storage, _ := v.(*ClientMockStorage)
	if storage == nil {
		return nil
	}
	storage.mu.RLock()
	var resident []*models.Mock
	if n := len(storage.filtered) + len(storage.unfiltered); n > 0 {
		resident = make([]*models.Mock, 0, n)
		resident = append(resident, storage.filtered...)
		resident = append(resident, storage.unfiltered...)
	}
	var disks []*proxyPkg.DiskMocks
	if storage.diskMocks != nil {
		disks = append(disks, storage.diskMocks)
	}
	if storage.unfilteredDisk != nil {
		disks = append(disks, storage.unfilteredDisk)
	}
	storage.mu.RUnlock()
	if len(disks) == 0 && len(resident) == 0 {
		return nil
	}

	var resOnce sync.Once
	var resIdx map[models.Kind]map[string][]*models.Mock
	buildResIdx := func() {
		if len(resident) == 0 {
			return
		}
		idx := make(map[models.Kind]map[string][]*models.Mock)
		for _, mk := range resident {
			if mk == nil || mk.Name == "" || mk.IsProtocolPhase() || mk.IsUndelivered() || models.IsMessageDelivery(mk) || mk.IsAsync() || mk.TestModeInfo.IsAsyncLane {
				continue
			}
			keys := models.RequestKeys(mk)
			if len(keys) == 0 {
				continue
			}
			byKey := idx[mk.Kind]
			if byKey == nil {
				byKey = make(map[string][]*models.Mock)
				idx[mk.Kind] = byKey
			}
			seenK := make(map[string]struct{}, len(keys))
			for _, k := range keys {
				if k == "" {
					continue
				}
				if _, dup := seenK[k]; dup {
					continue
				}
				seenK[k] = struct{}{}
				byKey[k] = append(byKey[k], mk)
			}
		}
		resIdx = idx
	}

	return func(kind models.Kind, keys []string, visit func(coreAgent.ColdCacheEntry) bool) error {
		seen := make(map[string]struct{})
		stopped := false
		for _, d := range disks {
			if stopped {
				break
			}
			err := d.RangeKeysMeta(kind, keys, func(e coreAgent.ColdCacheEntry) bool {
				if e.Name == "" {
					return true
				}
				if _, dup := seen[e.Name]; dup {
					return true
				}
				seen[e.Name] = struct{}{}
				if !visit(e) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
		}
		if stopped || len(resident) == 0 {
			return nil
		}
		resOnce.Do(buildResIdx)
		byKey := resIdx[kind]
		if len(byKey) == 0 {
			return nil
		}
		for _, k := range keys {
			if k == "" {
				continue
			}
			for _, mk := range byKey[k] {
				if _, dup := seen[mk.Name]; dup {
					continue
				}
				seen[mk.Name] = struct{}{}
				m := mk
				if !visit(coreAgent.ColdCacheEntry{
					Name:       m.Name,
					RecordedAt: m.Spec.ReqTimestampMock,
					Key:        k,
					Load:       func() (*models.Mock, error) { return m, nil },
				}) {
					return nil
				}
			}
		}
		return nil
	}
}

// allRecordedForOriginIndex returns a complete-set enumerator over EVERY
// recording currently stored on the agent across all kinds — both resident
// (filtered + unfiltered) and on-disk (diskMocks + unfilteredDisk) — each once
// by name. Returns nil if no ClientMockStorage has been stored yet.
func (a *Agent) allRecordedForOriginIndex() func(visit func(name string, load func() (*models.Mock, error)) bool) error {
	return a.allRecorded(false)
}

// allRecordedRequestsOnly is the explicit opt-in counterpart to
// allRecordedForOriginIndex that reads on-disk mocks via RangeAllRequestsOnly,
// leaving spilled response payloads elided on disk.
func (a *Agent) allRecordedRequestsOnly() func(visit func(name string, load func() (*models.Mock, error)) bool) error {
	return a.allRecorded(true)
}

func (a *Agent) allRecorded(requestsOnly bool) func(visit func(name string, load func() (*models.Mock, error)) bool) error {
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		return nil
	}
	storage, _ := v.(*ClientMockStorage)
	if storage == nil {
		return nil
	}
	storage.mu.RLock()
	resident := make([]*models.Mock, 0, len(storage.filtered)+len(storage.unfiltered))
	resident = append(resident, storage.filtered...)
	resident = append(resident, storage.unfiltered...)
	var disks []*proxyPkg.DiskMocks
	if storage.diskMocks != nil {
		disks = append(disks, storage.diskMocks)
	}
	if storage.unfilteredDisk != nil {
		disks = append(disks, storage.unfilteredDisk)
	}
	storage.mu.RUnlock()
	return func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		seen := make(map[string]struct{}, len(resident))
		unnamed := 0
		for _, mk := range resident {
			if mk == nil {
				continue
			}
			name := mk.Name
			if name != "" {
				if _, dup := seen[name]; dup {
					continue
				}
				seen[name] = struct{}{}
			} else {
				unnamed++
				name = fmt.Sprintf("__resident_%d", unnamed)
			}
			m := mk
			if !visit(name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		for diskIdx, d := range disks {
			stopped := false
			rangeFn := d.RangeAll
			if requestsOnly {
				rangeFn = d.RangeAllRequestsOnly
			}
			err := rangeFn(func(name string, load func() (*models.Mock, error)) bool {
				// Namespace synthetic unnamed "__disk_<off>" entries per disk
				// so unnamed mocks at identical byte offsets across diskMocks
				// and unfilteredDisk never collide in seen.
				if strings.HasPrefix(name, "__disk_") {
					name = fmt.Sprintf("__disk%d_%s", diskIdx, name[len("__disk_"):])
				} else if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
					seen[name] = struct{}{}
				}
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
			if stopped {
				return nil
			}
		}
		return nil
	}
}
