package proxy

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func rtTestMongoMock(name, serviceID, respOwner string, ts time.Time) *models.Mock {
	m := mongoFindMock(name, serviceID, -1, "owner", respOwner, ts)
	if !models.MarkReadThrough(m) {
		panic("rtTestMongoMock failed MarkReadThrough")
	}
	if name == "" {
		key, _ := models.ReadThroughKey(m)
		m.Name = models.ReadThroughMockName(key)
	}
	return m
}

func rtTestHTTPMock(name, path, body string, ts time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.Version("api.keploy.io/v1beta2"),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"destAddr": "cfg.internal:8080",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://cfg.internal:8080" + path,
				Header: map[string]string{"Host": "cfg.internal:8080"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       body,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
	}
	if !models.MarkReadThrough(m) {
		panic("rtTestHTTPMock failed MarkReadThrough")
	}
	if name == "" {
		key, _ := models.ReadThroughKey(m)
		m.Name = models.ReadThroughMockName(key)
	}
	return m
}

// TestReadThroughMemo_CrossListDuplicateAndConflictPoisoning is the D2 proof row:
// same mock name (mock-rt-<key>) and same canonical key with different response
// payloads across filtered/unfiltered/explicitStartup must NEVER fail open,
// either on the first staging or on a later staging.
func TestReadThroughMemo_CrossListDuplicateAndConflictPoisoning(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

			t.Run("first staging filtered vs unfiltered same name different response", func(t *testing.T) {
				mm := NewMockManager(nil, nil, zap.NewNop())
				mA := rtTestMongoMock("", "svc-dup-1", "owner-A", base.Add(-2*time.Minute))
				mB := rtTestMongoMock(mA.Name, "svc-dup-1", "owner-B", base.Add(-1*time.Minute))
				if mA.Name != mB.Name {
					t.Fatalf("precondition: want same name, got %q vs %q", mA.Name, mB.Name)
				}
				mm.SetMocksWithWindow([]*models.Mock{mA.ShallowCopy()}, []*models.Mock{mB.ShallowCopy()}, models.BaseTime, base.Add(time.Hour))
				live := mongoFindMock("live", "svc-dup-1", -1, "owner", "", base)
				if got, ok := mm.MatchReadThrough(live); ok || got != nil {
					t.Fatalf("cross-list conflicting response must be poisoned on first staging, got %v", got)
				}
				// Must remain poisoned on later stagings.
				for i := 1; i <= 5; i++ {
					start := base.Add(time.Duration(i) * time.Minute)
					mm.SetMocksWithWindow([]*models.Mock{mA.ShallowCopy()}, []*models.Mock{mB.ShallowCopy()}, start, start.Add(10*time.Second))
					if got, ok := mm.MatchReadThrough(live); ok || got != nil {
						t.Fatalf("UMP %d: cross-list conflict failed open, got %v", i, got)
					}
				}
			})

			t.Run("first staging filtered vs explicitStartup same name different response", func(t *testing.T) {
				mm := NewMockManager(nil, nil, zap.NewNop())
				mA := rtTestHTTPMock("", "/v1/flags", `{"v":1}`, base.Add(-2*time.Minute))
				mB := rtTestHTTPMock(mA.Name, "/v1/flags", `{"v":2}`, base.Add(-1*time.Minute))
				mm.SetMocksWithWindowThreeTier([]*models.Mock{mA.ShallowCopy()}, nil, []*models.Mock{mB.ShallowCopy()}, models.BaseTime, base.Add(time.Hour))
				live := &models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{"destAddr": "cfg.internal:8080"},
						HTTPReq:  mA.Spec.HTTPReq,
					},
				}
				if got, ok := mm.MatchReadThrough(live); ok || got != nil {
					t.Fatalf("filtered vs explicitStartup conflict must be poisoned, got %v", got)
				}
			})

			t.Run("later staging introduces conflicting unfiltered copy with same name", func(t *testing.T) {
				mm := NewMockManager(nil, nil, zap.NewNop())
				mA := rtTestMongoMock("", "svc-dup-late", "owner-A", base.Add(-2*time.Minute))
				mB := rtTestMongoMock(mA.Name, "svc-dup-late", "owner-B", base.Add(-1*time.Minute))
				// UMP 0: only mA -> serves cleanly.
				mm.SetMocksWithWindow([]*models.Mock{mA.ShallowCopy()}, nil, models.BaseTime, base.Add(time.Hour))
				live := mongoFindMock("live", "svc-dup-late", -1, "owner", "", base)
				if _, ok := mm.MatchReadThrough(live); !ok {
					t.Fatal("UMP 0: expected mA to match before conflict arrives")
				}
				// UMP 1: mA in filtered (memo hit!), mB in unfiltered (distinct payload) -> must poison!
				mm.SetMocksWithWindow([]*models.Mock{mA.ShallowCopy()}, []*models.Mock{mB.ShallowCopy()}, base, base.Add(10*time.Second))
				if got, ok := mm.MatchReadThrough(live); ok || got != nil {
					t.Fatalf("UMP 1: late cross-list conflict failed open, got %v", got)
				}
				// UMP 2..5: even with only mA staged, key stays poisoned for the set.
				for i := 2; i <= 5; i++ {
					start := base.Add(time.Duration(i) * time.Minute)
					mm.SetMocksWithWindow([]*models.Mock{mA.ShallowCopy()}, nil, start, start.Add(10*time.Second))
					if got, ok := mm.MatchReadThrough(live); ok || got != nil {
						t.Fatalf("UMP %d: poisoned key resurrected, got %v", i, got)
					}
				}
			})
		})
	}
}

// TestReadThroughMemo_ConflictSentinelPairAcross60UMPs is the §4(d) row for the
// recorder's mock-rt-X / mock-rt-X-conflict pair: poisoned on UMP 1 and stays
// poisoned across UMPs 2..60, while ResetForReplaySession clears the memo and
// allows a clean next set.
func TestReadThroughMemo_ConflictSentinelPairAcross60UMPs(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
			mm := NewMockManager(nil, nil, zap.NewNop())

			baseRT := rtTestMongoMock("", "svc-conflict", "owner-1", base.Add(-2*time.Minute))
			key, ok := models.ReadThroughKey(baseRT)
			if !ok {
				t.Fatal("ReadThroughKey failed")
			}
			conflictRT := rtTestMongoMock(models.ReadThroughConflictMockName(key), "svc-conflict", "owner-2", base.Add(-1*time.Minute))
			healthyRT := rtTestMongoMock("", "svc-healthy", "owner-ok", base.Add(-2*time.Minute))

			liveConflict := mongoFindMock("live-c", "svc-conflict", -1, "owner", "", base)
			liveHealthy := mongoFindMock("live-h", "svc-healthy", -1, "owner", "", base)

			mm.SetMocksWithWindow([]*models.Mock{baseRT.ShallowCopy(), conflictRT.ShallowCopy(), healthyRT.ShallowCopy()}, nil, models.BaseTime, base.Add(2*time.Hour))
			if got, matched := mm.MatchReadThrough(liveConflict); matched || got != nil {
				t.Fatalf("UMP 0: conflict sentinel pair must be poisoned, got %v", got)
			}
			if _, matched := mm.MatchReadThrough(liveHealthy); !matched {
				t.Fatal("UMP 0: healthy readThrough mock should match")
			}

			for i := 1; i <= 60; i++ {
				start := base.Add(time.Duration(i) * 10 * time.Second)
				mm.SetMocksWithWindow([]*models.Mock{baseRT.ShallowCopy(), conflictRT.ShallowCopy(), healthyRT.ShallowCopy()}, nil, start, start.Add(5*time.Second))
				if got, matched := mm.MatchReadThrough(liveConflict); matched || got != nil {
					t.Fatalf("UMP %d: conflict sentinel pair failed open, got %v", i, got)
				}
				if _, matched := mm.MatchReadThrough(liveHealthy); !matched {
					t.Fatalf("UMP %d: healthy readThrough mock stopped matching", i)
				}
			}

			// ResetForReplaySession + next set boundary clears memo & poisoned state.
			mm.ResetForReplaySession()
			mm.readThrough.memo.mu.Lock()
			memoLen := len(mm.readThrough.memo.entries)
			mm.readThrough.memo.mu.Unlock()
			if memoLen != 0 {
				t.Fatalf("ResetForReplaySession left %d memo entries, want 0", memoLen)
			}
			// New set with only baseRT (no conflict sentinel) serves cleanly again.
			mm.SetMocksWithWindow([]*models.Mock{baseRT.ShallowCopy()}, nil, models.BaseTime, base.Add(2*time.Hour))
			if _, matched := mm.MatchReadThrough(liveConflict); !matched {
				t.Fatal("new set after ResetForReplaySession should serve unconflicted key")
			}
		})
	}
}

// TestReadThroughStore_ConflictRemovesOrderAndFreesCapacity verifies that a
// conflicted key is removed from both the maps and the FIFO order slice, does
// not keep pinning bytes, and does not consume the entry cap.
func TestReadThroughStore_ConflictRemovesOrderAndFreesCapacity(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	a := rtTestHTTPMock("", "/conflict", `{"v":1}`, base)
	b := rtTestHTTPMock("", "/conflict", `{"v":2}`, base.Add(time.Millisecond))
	keyA, okA := models.ReadThroughKey(a)
	keyB, okB := models.ReadThroughKey(b)
	if !okA || !okB || keyA != keyB {
		t.Fatalf("conflict fixture keys = (%q,%v) vs (%q,%v), want same valid key", keyA, okA, keyB, okB)
	}
	digestA := models.ReadThroughResponseDigest(a)
	digestB := models.ReadThroughResponseDigest(b)
	if digestA == digestB {
		t.Fatal("conflict fixture responses must have distinct digests")
	}

	var s readThroughStore
	s.upsertKeyWithDigest(a, keyA, digestA, 2, zap.NewNop())
	if len(s.order) != 1 || s.bytes <= 0 {
		t.Fatalf("initial upsert: order=%d bytes=%d, want 1 and >0", len(s.order), s.bytes)
	}

	s.upsertKeyWithDigest(b, keyB, digestB, 2, zap.NewNop())
	if len(s.order) != 0 || len(s.orderKeys) != 0 {
		t.Fatalf("conflict left order=%d orderKeys=%d, want both 0", len(s.order), len(s.orderKeys))
	}
	if len(s.byKey) != 0 || len(s.byName) != 0 || len(s.respDigest) != 0 || s.bytes != 0 {
		t.Fatalf("conflict left byKey=%d byName=%d respDigest=%d bytes=%d, want all empty/0",
			len(s.byKey), len(s.byName), len(s.respDigest), s.bytes)
	}
	if _, poisoned := s.conflicted[keyA]; !poisoned {
		t.Fatal("conflicted key was not poisoned")
	}

	// Two unique keys must still fit under capEntries=2 after the conflict, and
	// the poisoned key must stay rejected.
	c := rtTestHTTPMock("", "/c", `{"ok":1}`, base.Add(2*time.Millisecond))
	d := rtTestHTTPMock("", "/d", `{"ok":1}`, base.Add(3*time.Millisecond))
	for _, mk := range []*models.Mock{c, d} {
		key, ok := models.ReadThroughKey(mk)
		if !ok {
			t.Fatalf("ReadThroughKey failed for %s", mk.Name)
		}
		s.upsertKeyWithDigest(mk, key, models.ReadThroughResponseDigest(mk), 2, zap.NewNop())
	}
	if len(s.order) != 2 || len(s.byKey) != 2 {
		t.Fatalf("after conflict: order=%d byKey=%d, want 2/2", len(s.order), len(s.byKey))
	}
	s.upsertKeyWithDigest(a, keyA, digestA, 2, zap.NewNop())
	if len(s.order) != 2 || len(s.byKey) != 2 {
		t.Fatalf("poisoned key was reinserted: order=%d byKey=%d", len(s.order), len(s.byKey))
	}
}

// TestReadThroughStore_LogsSizeOnStaging verifies that every staging logs the
// read-through store's entry count and estimated bytes at debug level.
func TestReadThroughStore_LogsSizeOnStaging(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.New(core))
	defer mm.Close()

	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rt := rtTestHTTPMock("", "/v1/log", `{"ok":1}`, base)
	mm.SetMocksWithWindow([]*models.Mock{rt}, nil, base, base.Add(10*time.Second))

	entries := logs.FilterMessage("mockmanager: session read-through store size").All()
	if len(entries) != 1 {
		t.Fatalf("got %d store-size debug logs, want 1", len(entries))
	}
	ctx := entries[0].ContextMap()
	if fmt.Sprint(ctx["entries"]) != "1" {
		t.Fatalf("store-size log entries = %v, want 1", ctx["entries"])
	}
	if ctx["bytes"] == nil || fmt.Sprint(ctx["bytes"]) == "0" {
		t.Fatalf("store-size log bytes = %v, want > 0", ctx["bytes"])
	}

	// A staging with no read-through mocks still logs the retained size.
	mm.SetMocksWithWindow(nil, nil, base.Add(time.Second), base.Add(20*time.Second))
	if got := len(logs.FilterMessage("mockmanager: session read-through store size").All()); got != 2 {
		t.Fatalf("got %d store-size debug logs after second staging, want 2", got)
	}
}

// TestDiskMocks_LoadBefore_SetOnLoadRace is the §4(d) SetOnLoad concurrency row:
// concurrent LoadBefore calls racing SetOnLoad must never cache a band decoded
// with the old onLoad under the new loadGen, and every LoadBefore after
// SetOnLoad returns must observe the new onLoad.
func TestDiskMocks_LoadBefore_SetOnLoadRace(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			disk, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				t.Fatalf("NewDiskMocks: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })

			base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
			for i := 0; i < 40; i++ {
				ts := base.Add(-time.Minute + time.Duration(i)*time.Millisecond)
				m := &models.Mock{
					Version: "api.keploy.io/v1beta2",
					Name:    fmt.Sprintf("boot-%02d", i),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "mocks",
							models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						},
						HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/boot/%d", i)},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
				}
				m.DeriveLifetime()
				if err := disk.Add(m); err != nil {
					t.Fatalf("Add: %v", err)
				}
			}
			disk.Finalize()

			// Populate initial cache (loadGen=0, onLoad=nil).
			got0, err := disk.LoadBefore(base)
			if err != nil || len(got0) != 40 {
				t.Fatalf("initial LoadBefore: len=%d err=%v", len(got0), err)
			}
			decodesAfterFirst := disk.BeforeDecodes()
			// Second LoadBefore at same gen hits cache with zero extra decodes.
			got0b, err := disk.LoadBefore(base)
			if err != nil || len(got0b) != 40 {
				t.Fatalf("cached LoadBefore: len=%d err=%v", len(got0b), err)
			}
			if disk.BeforeDecodes() != decodesAfterFirst {
				t.Fatalf("expected 0 extra decodes on cache hit, got %d -> %d", decodesAfterFirst, disk.BeforeDecodes())
			}

			// Hammer LoadBefore concurrently while SetOnLoad steps through v1..v20.
			var stop atomic.Bool
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for !stop.Load() {
						mocks, loadErr := disk.LoadBefore(base)
						if loadErr != nil {
							t.Errorf("concurrent LoadBefore: %v", loadErr)
							return
						}
						if len(mocks) != 40 {
							t.Errorf("concurrent LoadBefore len=%d, want 40", len(mocks))
							return
						}
					}
				}()
			}
			for step := 1; step <= 20; step++ {
				tag := fmt.Sprintf("v%d", step)
				disk.SetOnLoad(func(m *models.Mock) {
					if m.Spec.Metadata == nil {
						m.Spec.Metadata = map[string]string{}
					}
					m.Spec.Metadata["learned"] = tag
				})
				// Verify immediately after SetOnLoad that a read sees at least tag.
				check, err := disk.LoadBefore(base)
				if err != nil {
					t.Fatalf("LoadBefore after SetOnLoad(%s): %v", tag, err)
				}
				for _, m := range check {
					if m.Spec.Metadata["learned"] != tag {
						t.Fatalf("stale cached mock after SetOnLoad(%s): got learned=%q on %s", tag, m.Spec.Metadata["learned"], m.Name)
					}
				}
			}
			stop.Store(true)
			wg.Wait()

			// Final verification: cached reads after v20 all return v20 without extra decodes.
			decBefore := disk.BeforeDecodes()
			finalMocks, err := disk.LoadBefore(base)
			if err != nil {
				t.Fatalf("final LoadBefore: %v", err)
			}
			if disk.BeforeDecodes() != decBefore {
				t.Fatalf("expected cache hit at v20, got decodes %d -> %d", decBefore, disk.BeforeDecodes())
			}
			for _, m := range finalMocks {
				if m.Spec.Metadata["learned"] != "v20" {
					t.Fatalf("final mock %s learned=%q, want v20", m.Name, m.Spec.Metadata["learned"])
				}
			}
		})
	}
}

// TestDiskMocks_LoadBefore_BudgetCap verifies that startupCacheBudget bounds
// cached entries and entries beyond the cap decode on demand cleanly.
func TestDiskMocks_LoadBefore_BudgetCap(t *testing.T) {
	disk, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		ts := base.Add(-time.Minute + time.Duration(i)*time.Second)
		m := &models.Mock{
			Version: "api.keploy.io/v1beta2",
			Name:    fmt.Sprintf("cap-%d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc/%d", i), Body: string(make([]byte, 2048))},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.DeriveLifetime()
		if err := disk.Add(m); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	disk.Finalize()
	// Budget allows ~2 entries (each ~2 KB record -> est ~5 KB) and forces tail entries to decode on demand.
	disk.SetStartupCacheBudget(12 << 10)

	got1, err := disk.LoadBefore(base)
	if err != nil || len(got1) != 5 {
		t.Fatalf("call 1: len=%d err=%v", len(got1), err)
	}
	dec1 := disk.BeforeDecodes()
	if dec1 != 5 {
		t.Fatalf("call 1 decodes = %d, want 5", dec1)
	}

	got2, err := disk.LoadBefore(base)
	if err != nil || len(got2) != 5 {
		t.Fatalf("call 2: len=%d err=%v", len(got2), err)
	}
	dec2 := disk.BeforeDecodes() - dec1
	if dec2 == 0 || dec2 >= 5 {
		t.Fatalf("call 2 decodes = %d, want 1..4 (partial cache bounded by budget)", dec2)
	}
	for i := range got1 {
		if got2[i].Name != got1[i].Name {
			t.Errorf("index %d: got %q, want %q", i, got2[i].Name, got1[i].Name)
		}
	}
}

// TestDiskMocks_LoadBefore_ShallowCopyIsolationMongoHTTP1HTTP2 is the §4(d)
// nested-Spec & ShallowCopy isolation row: serving the same startup mock across
// consecutive tests for Mongo (spilled HydrateResponse), HTTP/1 (spilled
// HydrateResponse + TestModeInfo), and HTTP/2 (GRPC_EXPORT/HTTP2 pooled
// TestModeInfo/timestamp re-stamp) produces identical answers to an uncached
// DiskMocks store (SetStartupCacheBudget(0)) while decoding only once.
func TestDiskMocks_LoadBefore_ShallowCopyIsolationMongoHTTP1HTTP2(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
			bigBody := string(make([]byte, 12<<10)) // >= 8 KiB -> response spills to disk

			buildStore := func(budget int64) *DiskMocks {
				d, err := NewDiskMocks(zap.NewNop())
				if err != nil {
					t.Fatalf("NewDiskMocks: %v", err)
				}
				d.SetStartupCacheBudget(budget)
				t.Cleanup(func() { _ = d.Close() })

				mongoBoot := &models.Mock{
					Version: "api.keploy.io/v1beta2",
					Name:    "boot-mongo",
					Kind:    models.Mongo,
					Spec: models.MockSpec{
						Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest, "destAddr": "mongo:27017"},
						MongoRequests: []models.MongoRequest{{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"cfg","$db":"app"} }`}},
						}},
						MongoResponses: []models.MongoResponse{{
							Header:  &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"blob":%q,"ok":1} }`, bigBody)}},
						}},
						ReqTimestampMock: base.Add(-3 * time.Minute),
						ResTimestampMock: base.Add(-3*time.Minute + time.Millisecond),
					},
				}
				http1Boot := &models.Mock{
					Version: "api.keploy.io/v1beta2",
					Name:    "boot-http1",
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest, "destAddr": "api:80"},
						HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api:80/boot"},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "text/plain"}, Body: bigBody},
						ReqTimestampMock: base.Add(-2 * time.Minute),
						ResTimestampMock: base.Add(-2*time.Minute + time.Millisecond),
					},
				}
				http2Boot := &models.Mock{
					Version: "api.keploy.io/v1beta2",
					Name:    "boot-http2",
					Kind:    models.GRPC_EXPORT,
					Spec: models.MockSpec{
						Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest, "destAddr": "grpc:443"},
						GRPCReq: &models.GrpcReq{
							Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Boot/Get"}},
							Body:    models.GrpcLengthPrefixedMessage{DecodedData: "req"},
						},
						GRPCResp: &models.GrpcResp{
							Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}},
							Body:    models.GrpcLengthPrefixedMessage{DecodedData: "resp-h2-original"},
						},
						ReqTimestampMock: base.Add(-1 * time.Minute),
						ResTimestampMock: base.Add(-1*time.Minute + time.Millisecond),
					},
				}
				for _, m := range []*models.Mock{mongoBoot, http1Boot, http2Boot} {
					m.DeriveLifetime()
					if err := d.Add(m); err != nil {
						t.Fatalf("Add(%s): %v", m.Name, err)
					}
				}
				d.Finalize()
				return d
			}

			uncached := buildStore(0)
			cached := buildStore(defaultStartupBandCacheBytes)

			// Simulate consecutive tests N and N+1: mutate TestModeInfo, hydrate spilled
			// responses, and re-stamp top-level Spec/TestModeInfo (HTTP/2 pooled update).
			serveCycle := func(d *DiskMocks, testNum int) (mongoSec, httpBody, h2Resp string, reqTs time.Time) {
				band, err := d.LoadBefore(base)
				if err != nil || len(band) != 3 {
					t.Fatalf("test %d LoadBefore: len=%d err=%v", testNum, len(band), err)
				}
				// Verify every returned mock starts unpooled and spilled where expected.
				if band[0].Pooled() || !band[0].HasSpilledResponse() {
					t.Fatalf("test %d: mongo mock pooled=%v spilled=%v, want false/true", testNum, band[0].Pooled(), band[0].HasSpilledResponse())
				}
				if band[1].Pooled() || !band[1].HasSpilledResponse() {
					t.Fatalf("test %d: http1 mock pooled=%v spilled=%v, want false/true", testNum, band[1].Pooled(), band[1].HasSpilledResponse())
				}
				// Simulate filter + pool + HTTP/2 in-place re-stamp on test N.
				for idx, m := range band {
					m.TestModeInfo.ID = testNum*100 + idx
					m.TestModeInfo.SortOrder = int64(testNum*1000 + idx)
					m.MarkPooled()
				}
				if err := band[0].HydrateResponse(); err != nil {
					t.Fatalf("test %d mongo HydrateResponse: %v", testNum, err)
				}
				if err := band[1].HydrateResponse(); err != nil {
					t.Fatalf("test %d http1 HydrateResponse: %v", testNum, err)
				}
				// Simulate HTTP/2 pooled in-place re-stamp of Spec timestamps and SortOrder.
				origTs := band[2].Spec.ReqTimestampMock
				band[2].Spec.ReqTimestampMock = base.Add(time.Duration(testNum) * time.Hour)
				band[2].Spec.ResTimestampMock = base.Add(time.Duration(testNum)*time.Hour + time.Second)
				band[2].TestModeInfo.SortOrder = 999999

				mongoMsg := band[0].Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
				return mongoMsg.Sections[0], band[1].Spec.HTTPResp.Body, band[2].Spec.GRPCResp.Body.DecodedData, origTs
			}

			for testNum := 1; testNum <= 3; testNum++ {
				uM, uH1, uH2, uTs := serveCycle(uncached, testNum)
				cM, cH1, cH2, cTs := serveCycle(cached, testNum)
				if uM != cM || uH1 != cH1 || uH2 != cH2 || !uTs.Equal(cTs) {
					t.Fatalf("test %d mismatch between uncached and cached startup band (ts %v vs %v)", testNum, uTs, cTs)
				}
			}
			if cached.BeforeDecodes() != 3 {
				t.Fatalf("cached store decoded %d records across 3 tests, want 3 (decode-once)", cached.BeforeDecodes())
			}
			if uncached.BeforeDecodes() != 9 {
				t.Fatalf("uncached store decoded %d records across 3 tests, want 9", uncached.BeforeDecodes())
			}
		})
	}
}
