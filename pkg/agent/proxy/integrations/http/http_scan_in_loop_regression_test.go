package http

import (
	"context"
	"encoding/base64"
	"fmt"
	nethttp "net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// scanLoopDiskDb is a race-free, counting disk-backed MockMemDb used to verify
// that HTTP/1.1 dynamic candidate-evaluation loops never perform unbounded
// per-candidate scans over the full on-disk recorded set.
type scanLoopDiskDb struct {
	*mockMemDb

	mu       sync.Mutex
	kept     map[any]any
	restaged map[any]func()
	cursors  map[string]int

	epoch  atomic.Uint64
	recGen atomic.Uint64

	allMocks       []*models.Mock
	byKey          map[string][]int
	enableKeyIndex bool
	windowMeta     any
	originSnap     *integrations.OriginIndexSnapshot

	readsByIdx     []atomic.Int64
	totalLoads     atomic.Int64
	rangeCalls     atomic.Int64
	rangeAllCalls  atomic.Int64
	rangeKindCalls atomic.Int64
	rangeKeyCalls  atomic.Int64
}

var (
	_ integrations.MockMemDb                        = (*scanLoopDiskDb)(nil)
	_ integrations.ParserKeep                       = (*scanLoopDiskDb)(nil)
	_ integrations.Restaged                         = (*scanLoopDiskDb)(nil)
	_ integrations.RecordedSetRanger                = (*scanLoopDiskDb)(nil)
	_ integrations.AllRecordedSetRanger             = (*scanLoopDiskDb)(nil)
	_ integrations.RecordedSetRequestsOnlyRanger    = (*scanLoopDiskDb)(nil)
	_ integrations.AllRecordedSetRequestsOnlyRanger = (*scanLoopDiskDb)(nil)
	_ integrations.RecordedSetKeyRanger             = (*scanLoopDiskDb)(nil)
	_ integrations.RecordedSetGenReader             = (*scanLoopDiskDb)(nil)
	_ integrations.StagingEpochReader               = (*scanLoopDiskDb)(nil)
	_ integrations.PrebuiltOriginIndexProvider      = (*scanLoopDiskDb)(nil)
	_ integrations.WindowBackstop                   = (*scanLoopDiskDb)(nil)
)

func newScanLoopDiskDb(allMocks []*models.Mock, recGen, epoch uint64, enableKeyIndex, withWindowMeta bool) *scanLoopDiskDb {
	originB := integrations.NewOriginIndexBuilder()
	var byKey map[string][]int
	if enableKeyIndex {
		byKey = make(map[string][]int, len(allMocks))
	}
	var acc *httpWindowMetaAccumulator
	if withWindowMeta {
		acc = newHTTPWindowMetaAccumulator()
	}
	for i, m := range allMocks {
		originB.AddMock(m, m.Name)
		if enableKeyIndex {
			for _, k := range recordedRequestKeys(m) {
				byKey[k] = append(byKey[k], i)
			}
		}
		if acc != nil {
			acc.Add(m)
		}
	}
	var wMeta any
	if acc != nil {
		wMeta = acc.Result()
	}
	db := &scanLoopDiskDb{
		mockMemDb:      &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		kept:           make(map[any]any),
		restaged:       make(map[any]func()),
		allMocks:       allMocks,
		byKey:          byKey,
		enableKeyIndex: enableKeyIndex,
		windowMeta:     wMeta,
		originSnap:     originB.Freeze(),
		readsByIdx:     make([]atomic.Int64, len(allMocks)),
	}
	db.recGen.Store(recGen)
	db.epoch.Store(epoch)
	return db
}

func (d *scanLoopDiskDb) recordLoad(idx int) {
	d.readsByIdx[idx].Add(1)
	d.totalLoads.Add(1)
}

func (d *scanLoopDiskDb) maxReadsPerRec() int64 {
	var maxV int64
	for i := range d.readsByIdx {
		if v := d.readsByIdx[i].Load(); v > maxV {
			maxV = v
		}
	}
	return maxV
}

func (d *scanLoopDiskDb) Keep(slot any, mk func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := mk()
	d.kept[slot] = v
	return v, true
}

func (d *scanLoopDiskDb) WhenRestaged(slot any, release func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restaged[slot] = release
}

func (d *scanLoopDiskDb) StagingEpoch() uint64 {
	return d.epoch.Load()
}

func (d *scanLoopDiskDb) RecordedSetGen() uint64 {
	return d.recGen.Load()
}

func (d *scanLoopDiskDb) PrebuiltOriginIndex() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
	return d.originSnap, integrations.PrebuiltOriginIndexReady
}

func (d *scanLoopDiskDb) MockCursorIndex(key string, n int) int {
	if n <= 1 {
		return 0
	}
	d.mu.Lock()
	cur := d.cursors[key]
	d.mu.Unlock()
	if cur > n-1 {
		cur = n - 1
	}
	return cur
}

func (d *scanLoopDiskDb) AdvanceMockCursor(key string, servedIdx, n int) {
	if n <= 1 {
		return
	}
	d.mu.Lock()
	if d.cursors == nil {
		d.cursors = make(map[string]int)
	}
	next := servedIdx + 1
	if cur := d.cursors[key]; cur > next {
		next = cur
	}
	if next > n {
		next = n
	}
	d.cursors[key] = next
	d.mu.Unlock()
}

func (d *scanLoopDiskDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.rangeCalls.Add(1)
	d.rangeAllCalls.Add(1)
	for i, m := range d.allMocks {
		idx, mc := i, m
		if !visit(mc.Name, func() (*models.Mock, error) {
			d.recordLoad(idx)
			return mc, nil
		}) {
			break
		}
	}
	return true, nil
}

func (d *scanLoopDiskDb) RangeAllRecordedSetRequestsOnly(_ integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.RangeAllRecordedSet(visit)
}

func (d *scanLoopDiskDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.rangeCalls.Add(1)
	d.rangeKindCalls.Add(1)
	if kind != models.HTTP {
		return true, nil
	}
	for i, m := range d.allMocks {
		idx, mc := i, m
		if !visit(mc.Name, func() (*models.Mock, error) {
			d.recordLoad(idx)
			return mc, nil
		}) {
			break
		}
	}
	return true, nil
}

func (d *scanLoopDiskDb) RangeRecordedSetRequestsOnly(_ integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.RangeRecordedSet(kind, visit)
}

func (d *scanLoopDiskDb) RangeRecordedSetByKeys(_ integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if !d.enableKeyIndex || kind != models.HTTP {
		return false, nil
	}
	d.rangeCalls.Add(1)
	d.rangeKeyCalls.Add(1)
	var seen map[int]struct{}
	if len(keys) > 1 {
		seen = make(map[int]struct{}, 64)
	}
	for _, k := range keys {
		for _, idx := range d.byKey[k] {
			if seen != nil {
				if _, dup := seen[idx]; dup {
					continue
				}
				seen[idx] = struct{}{}
			}
			mc := d.allMocks[idx]
			curIdx := idx
			if !visit(mc.Name, func() (*models.Mock, error) {
				d.recordLoad(curIdx)
				return mc, nil
			}) {
				return true, nil
			}
		}
	}
	return true, nil
}

// WindowBackstop methods.
func (d *scanLoopDiskDb) BeginWindowCall() func()                            { return func() {} }
func (d *scanLoopDiskDb) EnsureWindowCohort(models.Kind, ...string) error    { return nil }
func (d *scanLoopDiskDb) HasDeferredGiantCohort(models.Kind, ...string) bool { return false }
func (d *scanLoopDiskDb) StreamWindowOffHeapCohort(models.Kind, []string, int, func([]*models.Mock) bool) error {
	return nil
}
func (d *scanLoopDiskDb) AdmitWindowMock(*models.Mock) error      { return nil }
func (d *scanLoopDiskDb) WindowKindActive(models.Kind) bool       { return false }
func (d *scanLoopDiskDb) WindowMissAnnotation(models.Kind) string { return "" }
func (d *scanLoopDiskDb) WindowTotalByKind(kind models.Kind) int {
	if kind == models.HTTP {
		return len(d.allMocks)
	}
	return 0
}
func (d *scanLoopDiskDb) WindowGlobalPoolMeta(kind models.Kind) any {
	if kind == models.HTTP {
		return d.windowMeta
	}
	return nil
}
func (d *scanLoopDiskDb) PinWindowKind(models.Kind, string) error { return nil }

func mkScanLoopCursorToken(prefix string, id int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%s-%04d", prefix, id)))
}

func mkScanLoopHTTPMock(name string, id int, method, rawURL, body string, reqBodyNoise map[string][]string) *models.Mock {
	ts := time.Date(2026, 12, 28, 10, 0, 0, id*1000, time.UTC)
	hdr := map[string]string{
		"Host": "api.local",
	}
	if body != "" {
		hdr["Content-Type"] = "application/json"
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": method,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				Header:     hdr,
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       fmt.Sprintf(`{"id":%d}`, id),
			},
			ReqBodyNoise:     reqBodyNoise,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			ID:         id,
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
}

func mkScanLoopLiveReq(method, rawURL, body string) *req {
	u, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	hdr := nethttp.Header{
		"Host": {"api.local"},
	}
	if body != "" {
		hdr.Set("Content-Type", "application/json")
	}
	return &req{
		method: method,
		url:    u,
		header: hdr,
		body:   []byte(body),
	}
}

func buildScanLoopCursorDataset(nPool, nTotal int) (pool []*models.Mock, allMocks []*models.Mock) {
	pool = make([]*models.Mock, 0, nPool)
	allMocks = make([]*models.Mock, 0, nTotal)
	for i := 0; i < nPool; i++ {
		cur := mkScanLoopCursorToken("cursor-page-rec", i)
		m := mkScanLoopHTTPMock(
			fmt.Sprintf("cand-%d", i),
			i,
			nethttp.MethodGet,
			"/v1/items?cursor="+cur,
			"",
			nil,
		)
		pool = append(pool, m)
		allMocks = append(allMocks, m)
	}
	for i := nPool; i < nTotal; i++ {
		m := mkScanLoopHTTPMock(
			fmt.Sprintf("filler-%d", i),
			i,
			nethttp.MethodPost,
			fmt.Sprintf("/v1/other/%d", i),
			`{"ok":true}`,
			nil,
		)
		allMocks = append(allMocks, m)
	}
	return pool, allMocks
}

func buildScanLoopWritePathDataset(nPool, nTotal int) (pool []*models.Mock, allMocks []*models.Mock) {
	pool = make([]*models.Mock, 0, nPool)
	allMocks = make([]*models.Mock, 0, nTotal)
	for i := 0; i < nPool; i++ {
		grp := "grp-0"
		if i >= 250 {
			grp = "grp-1"
		}
		m := mkScanLoopHTTPMock(
			fmt.Sprintf("order-%d", i),
			i,
			nethttp.MethodPost,
			fmt.Sprintf("/v1/orders/%d", 100001+i),
			fmt.Sprintf(`{"action":"confirm","group":%q}`, grp),
			nil,
		)
		pool = append(pool, m)
		allMocks = append(allMocks, m)
	}
	learnedNoise := map[string][]string{"url.path.2": {}}
	for i := nPool; i < nTotal; i++ {
		m := mkScanLoopHTTPMock(
			fmt.Sprintf("shipment-%d", i),
			i,
			nethttp.MethodPost,
			fmt.Sprintf("/v1/shipments/%d", 200001+i),
			`{"ship":true}`,
			learnedNoise,
		)
		allMocks = append(allMocks, m)
	}
	return pool, allMocks
}

// TestHTTP_ScanInLoop_Site1_HasQueryParamValueInRecordedSet exercises the
// queryCursorDiff loop site calling hasQueryParamValueInRecordedSet across
// 256 own candidates with 4,096 total recordings on disk.
func TestHTTP_ScanInLoop_Site1_HasQueryParamValueInRecordedSet(t *testing.T) {
	const (
		nPool    = 256
		nTotal   = 4096
		nCallers = 200
	)
	pool, allMocks := buildScanLoopCursorDataset(nPool, nTotal)
	ownAll := func(*models.Mock) bool { return true }

	t.Run("1_caller", func(t *testing.T) {
		db := newScanLoopDiskDb(allMocks, 1, 1, false, false)
		h := &HTTP{Logger: zap.NewNop()}
		ctx := context.Background()
		in := mkScanLoopLiveReq(nethttp.MethodGet, "/v1/items?cursor="+mkScanLoopCursorToken("cursor-page-live", 9999), "")
		live := liveDestination(ctx, in)

		start := time.Now()
		served, _, _, err := h.strictDynamicValServeMode(ctx, in, live, pool, ownAll, db, strictNoise{}, false, nil, nil, false, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("strictDynamicValServeMode err: %v", err)
		}
		if served != nil {
			t.Fatalf("expected nil serve on ambiguous multi-cursor pool, got %s", served.Name)
		}

		maxReads := db.maxReadsPerRec()
		t.Logf("[Site1 1_caller] elapsed=%v totalLoads=%d maxReadsPerRec=%d rangeCalls=%d (all=%d kind=%d key=%d)",
			elapsed, db.totalLoads.Load(), maxReads, db.rangeCalls.Load(),
			db.rangeAllCalls.Load(), db.rangeKindCalls.Load(), db.rangeKeyCalls.Load())
		if elapsed > time.Second {
			t.Errorf("Site 1 1_caller elapsed=%v, want <= 1s", elapsed)
		}
		if maxReads > 2 {
			t.Errorf("Site 1 1_caller maxReadsPerRec=%d, want <= 2", maxReads)
		}
	})

	t.Run("200_concurrent_callers", func(t *testing.T) {
		db := newScanLoopDiskDb(allMocks, 1, 1, false, false)
		h := &HTTP{Logger: zap.NewNop()}

		errs := make([]error, nCallers)
		servedNames := make([]string, nCallers)
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < nCallers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				ctx := context.Background()
				in := mkScanLoopLiveReq(nethttp.MethodGet, "/v1/items?cursor="+mkScanLoopCursorToken("cursor-page-live", 9000+idx), "")
				live := liveDestination(ctx, in)
				served, _, _, err := h.strictDynamicValServeMode(ctx, in, live, pool, ownAll, db, strictNoise{}, false, nil, nil, false, nil)
				errs[idx] = err
				if served != nil {
					servedNames[idx] = served.Name
				}
			}(i)
		}

		start := time.Now()
		close(gate)
		wg.Wait()
		elapsed := time.Since(start)

		for i := 0; i < nCallers; i++ {
			if errs[i] != nil {
				t.Fatalf("caller %d err: %v", i, errs[i])
			}
			if servedNames[i] != "" {
				t.Fatalf("caller %d served=%s, want nil on ambiguous multi-cursor pool", i, servedNames[i])
			}
		}

		maxReads := db.maxReadsPerRec()
		maxReadsPerCall := float64(maxReads) / float64(nCallers)
		t.Logf("[Site1 200_concurrent_callers] elapsed=%v totalLoads=%d maxReadsPerRec=%d maxReadsPerRecPerCall=%.4f rangeCalls=%d (all=%d kind=%d key=%d)",
			elapsed, db.totalLoads.Load(), maxReads, maxReadsPerCall, db.rangeCalls.Load(),
			db.rangeAllCalls.Load(), db.rangeKindCalls.Load(), db.rangeKeyCalls.Load())
		if maxReads > 2 {
			t.Errorf("Site 1 200_concurrent_callers maxReadsPerRec=%d (perCall=%.4f), want <= 2 total via per-set singleflight", maxReads, maxReadsPerCall)
		}
	})
}

// TestHTTP_ScanInLoop_Site2_HasExactCallElsewhereInSet exercises the
// queryCursorDiff loop site calling h.hasExactCallElsewhereInSet across 256
// own candidates with 4,096 recordings on disk when exactSetSnapshot is not
// available and RangeRecordedSet runs directly.
func TestHTTP_ScanInLoop_Site2_HasExactCallElsewhereInSet(t *testing.T) {
	const (
		nPool    = 256
		nTotal   = 4096
		nCallers = 200
	)
	pool, allMocks := buildScanLoopCursorDataset(nPool, nTotal)
	ownAll := func(*models.Mock) bool { return true }

	t.Run("1_caller", func(t *testing.T) {
		// recGen=0, epoch=1: httpKnownSetKey uses StagingEpoch=1 for Site 1
		// while getOrBuildExactSetSnapshotForNoise falls through so Site 2
		// invokes RangeRecordedSet directly.
		db := newScanLoopDiskDb(allMocks, 0, 1, false, false)
		h := &HTTP{Logger: zap.NewNop()}
		ctx := context.Background()
		in := mkScanLoopLiveReq(nethttp.MethodGet, "/v1/items?cursor="+mkScanLoopCursorToken("cursor-page-live", 9999), "")
		live := liveDestination(ctx, in)

		start := time.Now()
		served, _, _, err := h.strictDynamicValServeMode(ctx, in, live, pool, ownAll, db, strictNoise{}, false, nil, nil, false, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("strictDynamicValServeMode err: %v", err)
		}
		if served != nil {
			t.Fatalf("expected nil serve on ambiguous multi-cursor pool, got %s", served.Name)
		}

		maxReads := db.maxReadsPerRec()
		kindCalls := db.rangeKindCalls.Load()
		t.Logf("[Site2 1_caller] elapsed=%v totalLoads=%d maxReadsPerRec=%d rangeCalls=%d (all=%d kind=%d key=%d)",
			elapsed, db.totalLoads.Load(), maxReads, db.rangeCalls.Load(),
			db.rangeAllCalls.Load(), kindCalls, db.rangeKeyCalls.Load())
		if elapsed > time.Second {
			t.Errorf("Site 2 1_caller elapsed=%v, want <= 1s", elapsed)
		}
		if maxReads > 2 {
			t.Errorf("Site 2 1_caller maxReadsPerRec=%d, want <= 2", maxReads)
		}
		if kindCalls > 1 {
			t.Errorf("Site 2 1_caller RangeRecordedSet calls=%d, want <= 1 via per-call memo", kindCalls)
		}
	})

	t.Run("200_concurrent_callers", func(t *testing.T) {
		db := newScanLoopDiskDb(allMocks, 0, 1, false, false)
		h := &HTTP{Logger: zap.NewNop()}

		errs := make([]error, nCallers)
		servedNames := make([]string, nCallers)
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < nCallers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				ctx := context.Background()
				in := mkScanLoopLiveReq(nethttp.MethodGet, "/v1/items?cursor="+mkScanLoopCursorToken("cursor-page-live", 9000+idx), "")
				live := liveDestination(ctx, in)
				served, _, _, err := h.strictDynamicValServeMode(ctx, in, live, pool, ownAll, db, strictNoise{}, false, nil, nil, false, nil)
				errs[idx] = err
				if served != nil {
					servedNames[idx] = served.Name
				}
			}(i)
		}

		start := time.Now()
		close(gate)
		wg.Wait()
		elapsed := time.Since(start)

		for i := 0; i < nCallers; i++ {
			if errs[i] != nil {
				t.Fatalf("caller %d err: %v", i, errs[i])
			}
			if servedNames[i] != "" {
				t.Fatalf("caller %d served=%s, want nil on ambiguous multi-cursor pool", i, servedNames[i])
			}
		}

		maxReads := db.maxReadsPerRec()
		maxReadsPerCall := float64(maxReads) / float64(nCallers)
		kindCalls := db.rangeKindCalls.Load()
		t.Logf("[Site2 200_concurrent_callers] elapsed=%v totalLoads=%d maxReadsPerRec=%d maxReadsPerRecPerCall=%.4f rangeCalls=%d (all=%d kind=%d key=%d)",
			elapsed, db.totalLoads.Load(), maxReads, maxReadsPerCall, db.rangeCalls.Load(),
			db.rangeAllCalls.Load(), kindCalls, db.rangeKeyCalls.Load())
		if maxReadsPerCall > 2.0 {
			t.Errorf("Site 2 200_concurrent_callers maxReadsPerRecPerCall=%.4f (maxReadsPerRec=%d), want <= 2.0", maxReadsPerCall, maxReads)
		}
		if kindCalls > nCallers {
			t.Errorf("Site 2 200_concurrent_callers RangeRecordedSet calls=%d, want <= %d (1 per call)", kindCalls, nCallers)
		}
	})
}

// TestHTTP_ScanInLoop_Site3_HasRoutePathInRecordedSet exercises the
// writePathDigitsDiff loop site calling h.hasRoutePathInRecordedSet across
// 256 own write candidates with 4,096 total recordings on disk.
func TestHTTP_ScanInLoop_Site3_HasRoutePathInRecordedSet(t *testing.T) {
	const (
		nPool    = 256
		nTotal   = 4096
		nCallers = 200
	)
	pool, allMocks := buildScanLoopWritePathDataset(nPool, nTotal)
	ownAll := func(*models.Mock) bool { return true }
	liveBody := `{"action":"confirm","group":"grp-0"}`

	t.Run("1_caller", func(t *testing.T) {
		db := newScanLoopDiskDb(allMocks, 1, 1, true, true)
		if got := len(db.byKey[requestKeyLearned(nethttp.MethodPost, 3)]); got != nTotal-nPool {
			t.Fatalf("expected %d learned POST/3 mocks in key index, got %d", nTotal-nPool, got)
		}
		h := &HTTP{Logger: zap.NewNop()}
		ctx := context.Background()
		in := mkScanLoopLiveReq(nethttp.MethodPost, "/v1/orders/999999", liveBody)
		live := liveDestination(ctx, in)

		start := time.Now()
		served, _, _, err := h.strictDynamicValServeMode(ctx, in, live, pool, ownAll, db, strictNoise{}, false, nil, nil, false, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("strictDynamicValServeMode err: %v", err)
		}
		if served == nil {
			t.Fatalf("expected valid serve on writePathDigitsDiff pool, got nil")
		}

		maxReads := db.maxReadsPerRec()
		keyCalls := db.rangeKeyCalls.Load()
		t.Logf("[Site3 1_caller] served=%s elapsed=%v totalLoads=%d maxReadsPerRec=%d rangeCalls=%d (all=%d kind=%d key=%d)",
			served.Name, elapsed, db.totalLoads.Load(), maxReads, db.rangeCalls.Load(),
			db.rangeAllCalls.Load(), db.rangeKindCalls.Load(), keyCalls)
		if elapsed > time.Second {
			t.Errorf("Site 3 1_caller elapsed=%v, want <= 1s", elapsed)
		}
		if maxReads > 2 {
			t.Errorf("Site 3 1_caller maxReadsPerRec=%d, want <= 2", maxReads)
		}
		if keyCalls > 2 {
			t.Errorf("Site 3 1_caller RangeRecordedSetByKeys calls=%d, want <= 2", keyCalls)
		}
	})

	t.Run("200_concurrent_callers", func(t *testing.T) {
		db := newScanLoopDiskDb(allMocks, 1, 1, true, true)
		h := &HTTP{Logger: zap.NewNop()}

		errs := make([]error, nCallers)
		servedNames := make([]string, nCallers)
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < nCallers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				ctx := context.Background()
				in := mkScanLoopLiveReq(nethttp.MethodPost, fmt.Sprintf("/v1/orders/%d", 990000+idx), liveBody)
				live := liveDestination(ctx, in)
				served, _, _, err := h.strictDynamicValServeMode(ctx, in, live, pool, ownAll, db, strictNoise{}, false, nil, nil, false, nil)
				errs[idx] = err
				if served != nil {
					servedNames[idx] = served.Name
				}
			}(i)
		}

		start := time.Now()
		close(gate)
		wg.Wait()
		elapsed := time.Since(start)

		for i := 0; i < nCallers; i++ {
			if errs[i] != nil {
				t.Fatalf("caller %d err: %v", i, errs[i])
			}
			if servedNames[i] == "" {
				t.Fatalf("caller %d served=nil, want non-nil serve on writePathDigitsDiff pool", i)
			}
		}

		maxReads := db.maxReadsPerRec()
		maxReadsPerCall := float64(maxReads) / float64(nCallers)
		keyCalls := db.rangeKeyCalls.Load()
		t.Logf("[Site3 200_concurrent_callers] elapsed=%v totalLoads=%d maxReadsPerRec=%d maxReadsPerRecPerCall=%.4f rangeCalls=%d (all=%d kind=%d key=%d)",
			elapsed, db.totalLoads.Load(), maxReads, maxReadsPerCall, db.rangeCalls.Load(),
			db.rangeAllCalls.Load(), db.rangeKindCalls.Load(), keyCalls)
		if maxReadsPerCall > 2.0 {
			t.Errorf("Site 3 200_concurrent_callers maxReadsPerRecPerCall=%.4f (maxReadsPerRec=%d), want <= 2.0", maxReadsPerCall, maxReads)
		}
		if keyCalls > 2*nCallers {
			t.Errorf("Site 3 200_concurrent_callers RangeRecordedSetByKeys calls=%d, want <= %d", keyCalls, 2*nCallers)
		}
	})
}
