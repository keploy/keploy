package proxy

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeCommonStoreMock(name string, kind models.Kind, ts time.Time, path string, bodySize int) *models.Mock {
	body := ""
	if bodySize > 0 {
		buf := make([]byte, bodySize)
		for i := range buf {
			buf[i] = byte('a' + (i % 26))
		}
		body = string(buf)
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
			Metadata: map[string]string{
				"type": "mocks",
			},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered:      true,
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	switch kind {
	case models.HTTP:
		m.Spec.HTTPReq = &models.HTTPReq{
			Method: models.Method("POST"),
			URL:    "http://api.local" + path,
			Header: map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			Body:   body,
		}
		m.Spec.HTTPResp = &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       `{"ok":true}`,
		}
	case models.Mongo:
		m.Spec.MongoRequests = []models.MongoRequest{
			{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"find":"%s","payload":"%s"} }`, path, body)},
				},
			},
		}
		m.Spec.MongoResponses = []models.MongoResponse{
			{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{`{ SectionSingle msg: {"ok":1} }`},
				},
			},
		}
	}
	return m
}

func TestDiskMocks_RangeKindAndRangeKeys_UseRecordingKeeperAndCache(t *testing.T) {
	modes := []struct {
		name        string
		indexBudget int64
	}{
		{name: "non_compact", indexBudget: 0},
		{name: "compact_flat", indexBudget: 16 << 20},
		{name: "compact_segmented", indexBudget: 4 << 10},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			defer func() { _ = d.Close() }()
			if tc.indexBudget > 0 {
				d.SetIndexBudget(tc.indexBudget)
			}

			base := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
			const nHTTP = 40
			const nMongo = 60
			for i := 0; i < nHTTP; i++ {
				if err := d.Add(makeCommonStoreMock(
					fmt.Sprintf("http-%03d", i),
					models.HTTP,
					base.Add(time.Duration(i*2)*time.Millisecond),
					fmt.Sprintf("/items/%d", i%4),
					256,
				)); err != nil {
					t.Fatalf("Add http-%d: %v", i, err)
				}
			}
			for i := 0; i < nMongo; i++ {
				if err := d.Add(makeCommonStoreMock(
					fmt.Sprintf("mongo-%03d", i),
					models.Mongo,
					base.Add(time.Duration(i*2+1)*time.Millisecond),
					fmt.Sprintf("coll_%d", i%3),
					256,
				)); err != nil {
					t.Fatalf("Add mongo-%d: %v", i, err)
				}
			}
			d.Finalize()

			tr := learn.NewTracker()
			tr.NewSet()
			d.SetRecordingKeeper(tr.KeepRecording)

			// 1. Repeated RangeKind decodes each Mongo mock at most once and caches sorted list.
			var firstNames []string
			for iter := 0; iter < 10; iter++ {
				var names []string
				err := d.RangeKind(models.Mongo, func(name string, load func() (*models.Mock, error)) bool {
					m, lerr := load()
					if lerr != nil {
						t.Fatalf("iter %d load %s: %v", iter, name, lerr)
					}
					if m == nil || m.Name != name || m.Kind != models.Mongo {
						t.Fatalf("iter %d unexpected mock %+v for %s", iter, m, name)
					}
					// Mutate returned copy to verify ShallowCopy isolation.
					m.Name = "mutated"
					names = append(names, name)
					return true
				})
				if err != nil {
					t.Fatalf("RangeKind iter %d: %v", iter, err)
				}
				if len(names) != nMongo {
					t.Fatalf("RangeKind iter %d got %d names, want %d", iter, len(names), nMongo)
				}
				if iter == 0 {
					firstNames = names
				} else if !slices.Equal(names, firstNames) {
					t.Fatalf("RangeKind iter %d order mismatch", iter)
				}
			}
			if got := d.RecordedReads(); got != nMongo {
				t.Fatalf("RecordedReads after 10x RangeKind(Mongo) = %d; want %d (single decode per mock)", got, nMongo)
			}

			// 2. Repeated RangeKeys uses keeper too (decodes matching HTTP mocks once).
			keys := models.RequestKeys(makeCommonStoreMock("probe", models.HTTP, base, "/items/0", 0))
			if len(keys) == 0 {
				t.Fatal("expected non-empty HTTP request keys")
			}
			readsBeforeKeys := d.RecordedReads()
			firstKeyCount := 0
			for iter := 0; iter < 10; iter++ {
				count := 0
				err := d.RangeKeys(models.HTTP, keys, func(name string, load func() (*models.Mock, error)) bool {
					m, lerr := load()
					if lerr != nil {
						t.Fatalf("RangeKeys iter %d load %s: %v", iter, name, lerr)
					}
					if m == nil || m.Name != name {
						t.Fatalf("RangeKeys iter %d unexpected mock %+v", iter, m)
					}
					count++
					return true
				})
				if err != nil {
					t.Fatalf("RangeKeys iter %d: %v", iter, err)
				}
				if count == 0 {
					t.Fatalf("RangeKeys iter %d got 0 matches", iter)
				}
				if iter == 0 {
					firstKeyCount = count
				} else if count != firstKeyCount {
					t.Fatalf("RangeKeys iter %d got %d, want %d", iter, count, firstKeyCount)
				}
			}
			if got := d.RecordedReads() - readsBeforeKeys; got != int64(firstKeyCount) {
				t.Fatalf("RangeKeys 10x decoded %d times; want %d (single decode per mock)", got, firstKeyCount)
			}

			// 3. SetOnLoad invalidates keeper via loadGen without serving stale copies.
			var onLoadCalls int
			d.SetOnLoad(func(m *models.Mock) {
				onLoadCalls++
				if m.Spec.Metadata == nil {
					m.Spec.Metadata = map[string]string{}
				}
				m.Spec.Metadata["reloaded"] = "yes"
			})
			reloadedSeen := 0
			if err := d.RangeKind(models.Mongo, func(name string, load func() (*models.Mock, error)) bool {
				m, lerr := load()
				if lerr != nil {
					t.Fatalf("after SetOnLoad load %s: %v", name, lerr)
				}
				if m.Spec.Metadata["reloaded"] != "yes" {
					t.Fatalf("mock %s missed SetOnLoad transform", name)
				}
				reloadedSeen++
				return true
			}); err != nil {
				t.Fatalf("RangeKind after SetOnLoad: %v", err)
			}
			if reloadedSeen != nMongo || onLoadCalls != nMongo {
				t.Fatalf("after SetOnLoad: seen=%d onLoadCalls=%d; want %d", reloadedSeen, onLoadCalls, nMongo)
			}

			// 4. ShrinkCaches + re-Add changing a mock's kind invalidates kindCache cleanly.
			d.ShrinkCaches()
			if err := d.Add(makeCommonStoreMock(
				"mongo-000",
				models.HTTP,
				base.Add(500*time.Millisecond),
				"/readded",
				64,
			)); err != nil {
				t.Fatalf("re-Add mongo-000 as HTTP: %v", err)
			}
			d.Finalize()
			var mongoAfter []string
			if err := d.RangeKind(models.Mongo, func(name string, _ func() (*models.Mock, error)) bool {
				mongoAfter = append(mongoAfter, name)
				return true
			}); err != nil {
				t.Fatalf("RangeKind(Mongo) after re-Add: %v", err)
			}
			if len(mongoAfter) != nMongo-1 || slices.Contains(mongoAfter, "mongo-000") {
				t.Fatalf("RangeKind(Mongo) after kind change: len=%d contains mongo-000=%v; want %d, false",
					len(mongoAfter), slices.Contains(mongoAfter, "mongo-000"), nMongo-1)
			}
		})
	}
}

func TestDiskMocks_RangeRecordedBefore_FastAndAnswerPlacedParity(t *testing.T) {
	modes := []struct {
		name        string
		indexBudget int64
	}{
		{name: "non_compact", indexBudget: 0},
		{name: "compact_flat", indexBudget: 16 << 20},
		{name: "compact_segmented", indexBudget: 4 << 10},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			defer func() { _ = d.Close() }()
			if tc.indexBudget > 0 {
				d.SetIndexBudget(tc.indexBudget)
			}

			base := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
			const total = 120
			for i := 0; i < total; i++ {
				if err := d.Add(makeCommonStoreMock(
					fmt.Sprintf("m-%03d", i),
					models.HTTP,
					base.Add(time.Duration(i)*time.Second),
					"/p",
					64,
				)); err != nil {
					t.Fatalf("Add %d: %v", i, err)
				}
			}
			d.Finalize()

			cut := base.Add(49 * time.Second)
			var got []string
			if err := d.RangeRecordedBefore(cut, func(m *models.Mock) bool {
				got = append(got, m.Name)
				return true
			}); err != nil {
				t.Fatalf("RangeRecordedBefore: %v", err)
			}
			if len(got) != 50 {
				t.Fatalf("got %d mocks before cut; want 50", len(got))
			}
			for i, name := range got {
				want := fmt.Sprintf("m-%03d", i)
				if name != want {
					t.Fatalf("got[%d]=%q; want %q", i, name, want)
				}
			}

			// Now register an answer-placed hook and add a per-test mock whose
			// ReqTimestampMock <= cut while its ResTimestampMock (PlaceOf) is far past cut.
			t.Cleanup(models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool {
				return m != nil && m.Name == "ap-early"
			}))
			ap := makeCommonStoreMock("ap-early", models.HTTP, base.Add(10*time.Second), "/ap", 64)
			ap.Spec.ResTimestampMock = base.Add(500 * time.Second)
			if !models.IsAnswerPlaced(ap) {
				t.Fatal("precondition: ap-early must be answer-placed")
			}
			if err := d.Add(ap); err != nil {
				t.Fatalf("Add ap-early: %v", err)
			}
			d.Finalize()

			var gotAfter []string
			if err := d.RangeRecordedBefore(cut, func(m *models.Mock) bool {
				gotAfter = append(gotAfter, m.Name)
				return true
			}); err != nil {
				t.Fatalf("RangeRecordedBefore with answer-placed: %v", err)
			}
			if len(gotAfter) != 51 || gotAfter[11] != "ap-early" {
				t.Fatalf("answer-placed mock missing or out of order in RangeRecordedBefore: len=%d got[11]=%q contains=%v",
					len(gotAfter), func() string {
						if len(gotAfter) > 11 {
							return gotAfter[11]
						}
						return ""
					}(), slices.Contains(gotAfter, "ap-early"))
			}
		})
	}
}

func TestDiskMocks_RangeKind_ConcurrentReadsAndInvalidation(t *testing.T) {
	d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = d.Close() }()
	d.SetIndexBudget(16 << 20)

	base := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	for i := 0; i < 80; i++ {
		if err := d.Add(makeCommonStoreMock(
			fmt.Sprintf("mongo-%03d", i),
			models.Mongo,
			base.Add(time.Duration(i)*time.Millisecond),
			"orders",
			128,
		)); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	d.Finalize()

	tr := learn.NewTracker()
	tr.NewSet()
	d.SetRecordingKeeper(tr.KeepRecording)

	// 1. Verify MockManager.PairingCandidates end-to-end decodes parked Mongo
	// mocks at most once across 20 repeated misses, then exercise real
	// concurrent readers + ShrinkCaches/SetOnLoad invalidation under -race.
	poolMock := makeCommonStoreMock("pool-bg", models.HTTP, base.Add(-time.Second), "/pool", 32)
	ownMock := makeCommonStoreMock("own-t1", models.HTTP, base.Add(-500*time.Millisecond), "/own", 32)
	mm := stagedManager(t, nil, []*models.Mock{poolMock, ownMock})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"pool-bg"}, nil)
	mm.SetRecordedOfKind(d.RangeKind)
	mm.SetPairing(true)
	mm.ServeExactTest("T1", []*models.Mock{ownMock})
	for miss := 0; miss < 20; miss++ {
		cands := mm.PairingCandidates(models.Mongo)
		if len(cands) != 80 {
			t.Fatalf("miss %d: PairingCandidates(Mongo) = %d; want 80", miss, len(cands))
		}
	}
	if got := d.RecordedReads(); got != 80 {
		t.Fatalf("PairingCandidates 20 misses decoded %d records; want 80 (single decode per mock)", got)
	}

	// 2. Concurrent PairingCandidates/RangeKind readers racing with ShrinkCaches
	// and SetOnLoad must stay race-free and return exact counts.
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				cands := mm.PairingCandidates(models.Mongo)
				if len(cands) != 80 {
					errCh <- fmt.Errorf("reader %d iter %d: PairingCandidates=%d want 80", id, i, len(cands))
					return
				}
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			d.ShrinkCaches()
			d.SetOnLoad(func(m *models.Mock) {
				if m != nil && m.Spec.Metadata != nil {
					_ = m.Spec.Metadata["type"]
				}
			})
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// 3. Concurrent RangeKind readers racing with Add() on a growing store must
	// never panic, race, or publish stale kindCache entries past kindCacheGen.
	dGrow, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget(grow): %v", err)
	}
	defer func() { _ = dGrow.Close() }()
	dGrow.SetIndexBudget(16 << 20)
	for i := 0; i < 20; i++ {
		if err := dGrow.Add(makeCommonStoreMock(fmt.Sprintf("grow-%03d", i), models.Mongo, base.Add(time.Duration(i)*time.Millisecond), "g", 64)); err != nil {
			t.Fatalf("seed grow-%d: %v", i, err)
		}
	}
	var growWG sync.WaitGroup
	growErrCh := make(chan error, 8)
	for g := 0; g < 4; g++ {
		growWG.Add(1)
		go func() {
			defer growWG.Done()
			for i := 0; i < 25; i++ {
				n := 0
				if err := dGrow.RangeKind(models.Mongo, func(_ string, load func() (*models.Mock, error)) bool {
					m, lerr := load()
					if lerr != nil || m == nil {
						growErrCh <- fmt.Errorf("grow load: %v", lerr)
						return false
					}
					n++
					return true
				}); err != nil {
					growErrCh <- err
					return
				}
				if n < 20 {
					growErrCh <- fmt.Errorf("grow RangeKind got %d < 20", n)
					return
				}
			}
		}()
	}
	growWG.Add(1)
	go func() {
		defer growWG.Done()
		for i := 20; i < 50; i++ {
			if err := dGrow.Add(makeCommonStoreMock(fmt.Sprintf("grow-%03d", i), models.Mongo, base.Add(time.Duration(i)*time.Millisecond), "g", 64)); err != nil {
				growErrCh <- err
				return
			}
		}
	}()
	growWG.Wait()
	close(growErrCh)
	for err := range growErrCh {
		t.Fatal(err)
	}
	finalCount := 0
	if err := dGrow.RangeKind(models.Mongo, func(_ string, _ func() (*models.Mock, error)) bool {
		finalCount++
		return true
	}); err != nil {
		t.Fatalf("final grow RangeKind: %v", err)
	}
	if finalCount != 50 {
		t.Fatalf("final grow RangeKind = %d; want 50 (stale kindCache must not be published)", finalCount)
	}
}

func TestCommonStore_ParityBenchmark(t *testing.T) {
	if os.Getenv("KEPLOY_COMMONSTORE_BENCH") != "1" {
		t.Skip("set KEPLOY_COMMONSTORE_BENCH=1 to run 100k common-store parity rows")
	}

	const totalMocks = 100_000
	base := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)

	measure := func(name string, fn func() (int64, error)) {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		extra, err := fn()
		dur := time.Since(start)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		runtime.GC()
		var settled runtime.MemStats
		runtime.ReadMemStats(&settled)
		allocMB := float64(after.TotalAlloc-before.TotalAlloc) / (1024 * 1024)
		heapMB := float64(settled.HeapAlloc) / (1024 * 1024)
		t.Logf("ROW=%s wall_ms=%.2f alloc_mb=%.2f heap_mb=%.2f extra=%d",
			name, float64(dur.Microseconds())/1000.0, allocMB, heapMB, extra)
	}

	// Build 100k compact DiskMocks store (98k HTTP + 2k Mongo).
	var d *DiskMocks
	measure("100k_load_and_finalize", func() (int64, error) {
		var err error
		d, err = NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
		if err != nil {
			return 0, err
		}
		d.SetIndexBudget(32 << 20)
		for i := 0; i < totalMocks; i++ {
			kind := models.HTTP
			path := fmt.Sprintf("/api/v1/svc-%d/orders", i%500)
			if i%50 == 0 {
				kind = models.Mongo
				path = fmt.Sprintf("orders_%d", i%20)
			}
			if err := d.Add(makeCommonStoreMock(
				fmt.Sprintf("mock-%06d", i),
				kind,
				base.Add(time.Duration(i)*time.Millisecond),
				path,
				128,
			)); err != nil {
				return 0, err
			}
		}
		d.Finalize()
		return int64(d.Len()), nil
	})
	defer func() { _ = d.Close() }()

	tr := learn.NewTracker()
	tr.NewSet()
	d.SetRecordingKeeper(tr.KeepRecording)

	// Row 2: 50 repeated RangeKind(Mongo) misses (2,000 Mongo mocks inside 100k store).
	measure("100k_rangekind_50_misses", func() (int64, error) {
		beforeReads := d.RecordedReads()
		for i := 0; i < 50; i++ {
			count := 0
			if err := d.RangeKind(models.Mongo, func(_ string, load func() (*models.Mock, error)) bool {
				m, err := load()
				if err != nil || m == nil {
					return false
				}
				count++
				return true
			}); err != nil {
				return 0, err
			}
			if count != 0 && count != 2000 {
				return 0, fmt.Errorf("got %d mongo mocks, want 0 (main) or 2000 (strict)", count)
			}
		}
		return d.RecordedReads() - beforeReads, nil
	})

	// Row 3: 50 repeated RangeKeys(HTTP) misses (worst-case shape-key fanout:
	// models.RequestKeys includes shape key "#POST\x004", matching all 98,000 HTTP
	// mocks inside the 100k store).
	probeKeys := models.RequestKeys(makeCommonStoreMock("probe", models.HTTP, base, "/api/v1/svc-1/orders", 0))
	tr.NewSet()
	measure("100k_rangekeys_50_misses", func() (int64, error) {
		beforeReads := d.RecordedReads()
		for i := 0; i < 50; i++ {
			count := 0
			if err := d.RangeKeys(models.HTTP, probeKeys, func(_ string, load func() (*models.Mock, error)) bool {
				m, err := load()
				if err != nil || m == nil {
					return false
				}
				count++
				return true
			}); err != nil {
				return 0, err
			}
			if count == 0 {
				return 0, fmt.Errorf("got 0 keyed HTTP mocks")
			}
		}
		return d.RecordedReads() - beforeReads, nil
	})

	// Row 4: 50 calls to RangeRecordedBefore at early cutoff (1,000 mocks inside 100k store).
	earlyCut := base.Add(999 * time.Millisecond)
	tr.NewSet()
	measure("100k_rangerecordedbefore_50_calls", func() (int64, error) {
		beforeReads := d.RecordedReads()
		for i := 0; i < 50; i++ {
			count := 0
			if err := d.RangeRecordedBefore(earlyCut, func(m *models.Mock) bool {
				if m != nil {
					count++
				}
				return true
			}); err != nil {
				return 0, err
			}
			if count != 1000 {
				return 0, fmt.Errorf("got %d mocks before earlyCut, want 1000", count)
			}
		}
		return d.RecordedReads() - beforeReads, nil
	})

	// Row 5 (give-up row): no keeper / keeper exhausted -> bounded RAM, zero OOM.
	d.SetRecordingKeeper(nil)
	measure("100k_rangekind_5_misses_giveup_nokeeper", func() (int64, error) {
		beforeReads := d.RecordedReads()
		for i := 0; i < 5; i++ {
			count := 0
			if err := d.RangeKind(models.Mongo, func(_ string, load func() (*models.Mock, error)) bool {
				m, err := load()
				if err != nil || m == nil {
					return false
				}
				count++
				return true
			}); err != nil {
				return 0, err
			}
			if count != 0 && count != 2000 {
				return 0, fmt.Errorf("got %d mongo mocks, want 0 (main) or 2000 (strict)", count)
			}
		}
		return d.RecordedReads() - beforeReads, nil
	})
}
